package content

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

var ErrOSSRekeyUnsupported = errors.New("content rekey requires atomic conditional writes unsupported by OSS")

type OSSConfig struct {
	Bucket          string
	Prefix          string
	Endpoint        string
	Region          string
	PathStyle       bool
	CredentialsFile string
	DisableCRC64    bool
	Client          *oss.Client
}

type OSS struct {
	master     []byte
	bucket     string
	prefix     string
	keyVersion int
	client     *oss.Client
}

var _ Rekeyer = (*OSS)(nil)

func NewOSS(master []byte, cfg OSSConfig, keyVersion int) (*OSS, error) {
	if len(master) != 32 {
		return nil, errors.New("content master key must be 32 bytes")
	}
	if strings.TrimSpace(cfg.Bucket) == "" {
		return nil, errors.New("content OSS bucket is required")
	}
	if keyVersion <= 0 {
		keyVersion = 1
	}
	if keyVersion > maxKeyVersion {
		return nil, errors.New("content key version is too large")
	}
	prefix, err := normalizeOSSPrefix(cfg.Prefix)
	if err != nil {
		return nil, err
	}
	if cfg.Endpoint != "" {
		endpoint, err := url.Parse(cfg.Endpoint)
		if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
			return nil, errors.New("content OSS endpoint is invalid")
		}
		if endpoint.Scheme != "https" && !(endpoint.Scheme == "http" && isLoopbackHost(endpoint.Hostname())) {
			return nil, errors.New("content OSS endpoint must use HTTPS or loopback HTTP")
		}
	}
	region := strings.TrimPrefix(cfg.Region, "oss-")
	if region == "" || strings.ContainsAny(region, "/\\\x00") {
		return nil, errors.New("content OSS region is required")
	}
	client := cfg.Client
	if client == nil {
		var provider credentials.CredentialsProvider
		if cfg.CredentialsFile != "" {
			id, secret, token, err := readOSSCredentials(cfg.CredentialsFile)
			if err != nil {
				return nil, err
			}
			provider = credentials.NewStaticCredentialsProvider(id, secret, token)
		} else {
			provider = credentials.NewEnvironmentVariableCredentialsProvider()
		}
		ossCfg := oss.NewConfig().
			WithRegion(region).
			WithEndpoint(cfg.Endpoint).
			WithCredentialsProvider(provider).
			WithUsePathStyle(cfg.PathStyle).
			WithRetryMaxAttempts(3).
			WithConnectTimeout(10 * time.Second).
			WithReadWriteTimeout(30 * time.Second).
			WithDisableUploadCRC64Check(cfg.DisableCRC64).
			WithDisableDownloadCRC64Check(cfg.DisableCRC64)
		client = oss.NewClient(ossCfg)
	}
	store := &OSS{
		master:     append([]byte(nil), master...),
		bucket:     cfg.Bucket,
		prefix:     prefix,
		keyVersion: keyVersion,
		client:     client,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	versioning, err := client.GetBucketVersioning(ctx, &oss.GetBucketVersioningRequest{Bucket: oss.Ptr(cfg.Bucket)})
	if err != nil {
		return nil, fmt.Errorf("verify content OSS bucket versioning: %w", err)
	}
	if versioning.VersionStatus != nil && (*versioning.VersionStatus == string(oss.VersionEnabled) || *versioning.VersionStatus == string(oss.VersionSuspended)) {
		return nil, errors.New("content OSS bucket must not use versioning")
	}
	return store, nil
}

func (s *OSS) Put(ctx context.Context, orgID string, plaintext []byte) (Ref, error) {
	if err := ctx.Err(); err != nil {
		return Ref{}, err
	}
	if !validOrgID(orgID) || len(plaintext) == 0 {
		return Ref{}, errors.New("content org and plaintext are required")
	}
	id, err := newContentID()
	if err != nil {
		return Ref{}, err
	}
	payload, err := sealObject(s.master, orgID, s.keyVersion, plaintext)
	if err != nil {
		return Ref{}, err
	}
	output, err := s.client.PutObject(ctx, &oss.PutObjectRequest{
		Bucket:          oss.Ptr(s.bucket),
		Key:             oss.Ptr(s.objectKey(orgID, id)),
		Body:            bytes.NewReader(payload),
		ContentType:     oss.Ptr("application/octet-stream"),
		ForbidOverwrite: oss.Ptr("true"),
	})
	if err != nil {
		return Ref{}, fmt.Errorf("write content object: %w", err)
	}
	if output.VersionId != nil {
		_, cleanupErr := s.client.DeleteObject(ctx, &oss.DeleteObjectRequest{
			Bucket: oss.Ptr(s.bucket), Key: oss.Ptr(s.objectKey(orgID, id)), VersionId: output.VersionId,
		})
		if cleanupErr != nil {
			return Ref{}, errors.New("content OSS bucket became versioned and version cleanup failed")
		}
		return Ref{}, errors.New("content OSS bucket became versioned")
	}
	digest := sha256.Sum256(plaintext)
	return Ref{
		ContentRef: contentRef(orgID, id, s.keyVersion),
		Hash:       "sha256:" + hex.EncodeToString(digest[:]),
		Bytes:      int64(len(plaintext)),
	}, nil
}

func (s *OSS) Get(ctx context.Context, orgID, contentRef string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validOrgID(orgID) {
		return nil, errors.New("invalid content organization")
	}
	id, _, err := parseRef(orgID, contentRef)
	if err != nil {
		return nil, err
	}
	output, err := s.client.GetObject(ctx, &oss.GetObjectRequest{
		Bucket: oss.Ptr(s.bucket), Key: oss.Ptr(s.objectKey(orgID, id)),
	})
	if err != nil {
		return nil, fmt.Errorf("read content object: %w", err)
	}
	defer output.Body.Close()
	payload, err := io.ReadAll(output.Body)
	if err != nil {
		return nil, fmt.Errorf("read content object: %w", err)
	}
	plaintext, _, err := openEnvelope(s.master, orgID, payload)
	if err != nil {
		return nil, err
	}
	return plaintext, nil
}

func (s *OSS) Rekey(ctx context.Context, orgID, contentRef string, targetVersion int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !validOrgID(orgID) || targetVersion <= 0 || targetVersion > maxKeyVersion {
		return 0, errors.New("invalid content rekey request")
	}
	if _, _, err := parseRef(orgID, contentRef); err != nil {
		return 0, err
	}
	return 0, ErrOSSRekeyUnsupported
}

func (s *OSS) Delete(ctx context.Context, orgID, contentRef string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validOrgID(orgID) {
		return errors.New("invalid content organization")
	}
	id, _, err := parseRef(orgID, contentRef)
	if err != nil {
		return err
	}
	output, err := s.client.DeleteObject(ctx, &oss.DeleteObjectRequest{
		Bucket: oss.Ptr(s.bucket), Key: oss.Ptr(s.objectKey(orgID, id)),
	})
	if err != nil {
		return fmt.Errorf("delete content object: %w", err)
	}
	if output.DeleteMarker || output.VersionId != nil {
		return errors.New("content OSS delete was not permanent")
	}
	return nil
}

func (s *OSS) objectKey(orgID, id string) string {
	key := orgHash(orgID) + "/" + id + ".enc"
	if s.prefix == "" {
		return key
	}
	return s.prefix + "/" + key
}

func newContentID() (string, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", errors.New("generate content id")
	}
	return hex.EncodeToString(id), nil
}

func normalizeOSSPrefix(prefix string) (string, error) {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return "", nil
	}
	for _, segment := range strings.Split(prefix, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, "\\\x00") {
			return "", errors.New("content OSS prefix is invalid")
		}
	}
	return prefix, nil
}

func readOSSCredentials(path string) (string, string, string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", "", "", errors.New("open content OSS credentials file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 64*1024 {
		return "", "", "", errors.New("content OSS credentials file is invalid")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return "", "", "", errors.New("content OSS credentials file permissions are too broad")
	}
	values := map[string]string{}
	section := ""
	scanner := bufio.NewScanner(io.LimitReader(file, 64*1024))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		if section != "default" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return "", "", "", errors.New("content OSS credentials file is invalid")
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if _, exists := values[key]; exists {
			return "", "", "", errors.New("content OSS credentials file has duplicate keys")
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return "", "", "", errors.New("read content OSS credentials file")
	}
	for _, pair := range [][2]string{
		{"aws_access_key_id", "oss_access_key_id"},
		{"aws_secret_access_key", "oss_access_key_secret"},
		{"aws_session_token", "oss_access_key_session_token"},
	} {
		if values[pair[0]] != "" && values[pair[1]] != "" && values[pair[0]] != values[pair[1]] {
			return "", "", "", errors.New("content OSS credentials file has conflicting credential aliases")
		}
	}
	id := values["aws_access_key_id"]
	if id == "" {
		id = values["oss_access_key_id"]
	}
	secret := values["aws_secret_access_key"]
	if secret == "" {
		secret = values["oss_access_key_secret"]
	}
	token := values["aws_session_token"]
	if token == "" {
		token = values["oss_access_key_session_token"]
	}
	if id == "" || secret == "" {
		return "", "", "", errors.New("content OSS credentials file is incomplete")
	}
	return id, secret, token, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

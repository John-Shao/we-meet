// Package content stores encrypted task text outside PostgreSQL.
//
// The local backend is an R0a pilot store: it derives a per-organization key
// from a process master key and writes AES-256-GCM objects under a private
// directory. It intentionally exposes no host path to callers.
package content

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const (
	refPrefix          = "content://work/"
	keyPrefix          = "we-meet-work-content:"
	envelopeMagic      = "WMEET-CONTENT-V2"
	envelopeHeaderLen  = len(envelopeMagic) + 4
	versionedKeyPrefix = keyPrefix + "\x00versioned\x00"
	maxKeyVersion      = int(^uint32(0) >> 1)
)

type Ref struct {
	ContentRef string
	Hash       string
	Bytes      int64
}

type Store interface {
	Put(ctx context.Context, orgID string, plaintext []byte) (Ref, error)
	Get(ctx context.Context, orgID, contentRef string) ([]byte, error)
	Delete(ctx context.Context, orgID, contentRef string) error
}

type Rekeyer interface {
	Store
	Rekey(ctx context.Context, orgID, contentRef string, targetVersion int) (int, error)
}

func validOrgID(orgID string) bool {
	return strings.TrimSpace(orgID) != "" && !strings.ContainsRune(orgID, '\x00')
}

type Local struct {
	master      []byte
	directory   string
	keyVersion  int
	writeFile   func(string, []byte) error
	replaceFile func(string, string) error
	syncDir     func(string) error
}

var _ Rekeyer = (*Local)(nil)

func NewLocal(master []byte, directory string, keyVersion int) (*Local, error) {
	if len(master) != 32 {
		return nil, fmt.Errorf("content master key must be 32 bytes")
	}
	if strings.TrimSpace(directory) == "" {
		return nil, fmt.Errorf("content directory is required")
	}
	if keyVersion <= 0 {
		keyVersion = 1
	}
	if keyVersion > maxKeyVersion {
		return nil, fmt.Errorf("content key version is too large")
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create content directory: %w", err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return nil, fmt.Errorf("secure content directory: %w", err)
	}
	return &Local{
		master:      append([]byte(nil), master...),
		directory:   directory,
		keyVersion:  keyVersion,
		writeFile:   writeFileSynced,
		replaceFile: replaceFileSynced,
		syncDir:     syncDirectory,
	}, nil
}

func (l *Local) Put(ctx context.Context, orgID string, plaintext []byte) (Ref, error) {
	if err := ctx.Err(); err != nil {
		return Ref{}, err
	}
	if !validOrgID(orgID) || len(plaintext) == 0 {
		return Ref{}, fmt.Errorf("content org and plaintext are required")
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return Ref{}, fmt.Errorf("generate content id: %w", err)
	}
	id := hex.EncodeToString(idBytes)
	payload, err := sealObject(l.master, orgID, l.keyVersion, plaintext)
	if err != nil {
		return Ref{}, err
	}

	lock, err := lockSnapshot(l.directory, false)
	if err != nil {
		return Ref{}, fmt.Errorf("lock content snapshot: %w", err)
	}
	defer lock.unlock()
	directory := filepath.Join(l.directory, orgHash(orgID))
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return Ref{}, fmt.Errorf("create content org directory: %w", err)
	}
	path := filepath.Join(directory, id+".enc")
	if err := l.writeObjectAtomic(path, payload); err != nil {
		return Ref{}, err
	}
	digest := sha256.Sum256(plaintext)
	return Ref{
		ContentRef: contentRef(orgID, id, l.keyVersion),
		Hash:       "sha256:" + hex.EncodeToString(digest[:]),
		Bytes:      int64(len(plaintext)),
	}, nil
}

func (l *Local) Get(ctx context.Context, orgID, contentRef string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validOrgID(orgID) {
		return nil, fmt.Errorf("invalid content organization")
	}
	id, _, err := parseRef(orgID, contentRef)
	if err != nil {
		return nil, err
	}
	lock, err := lockSnapshot(l.directory, false)
	if err != nil {
		return nil, fmt.Errorf("lock content snapshot: %w", err)
	}
	defer lock.unlock()
	payload, err := os.ReadFile(filepath.Join(l.directory, orgHash(orgID), id+".enc"))
	if err != nil {
		return nil, fmt.Errorf("read content object: %w", err)
	}
	plaintext, _, err := openEnvelope(l.master, orgID, payload)
	if err != nil {
		return nil, err
	}
	return plaintext, nil
}

func (l *Local) Rekey(ctx context.Context, orgID, contentRef string, targetVersion int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !validOrgID(orgID) || targetVersion <= 0 || targetVersion > maxKeyVersion {
		return 0, fmt.Errorf("invalid content rekey request")
	}
	id, _, err := parseRef(orgID, contentRef)
	if err != nil {
		return 0, err
	}
	lock, err := lockSnapshot(l.directory, true)
	if err != nil {
		return 0, fmt.Errorf("lock content snapshot: %w", err)
	}
	defer lock.unlock()
	path := filepath.Join(l.directory, orgHash(orgID), id+".enc")
	payload, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read content object: %w", err)
	}
	plaintext, currentVersion, err := openEnvelope(l.master, orgID, payload)
	if err != nil {
		return 0, err
	}
	if targetVersion < currentVersion {
		return 0, fmt.Errorf("content key version downgrade is forbidden")
	}
	if targetVersion == currentVersion {
		if err := l.syncDir(path); err != nil {
			return 0, err
		}
		return currentVersion, nil
	}
	digest := sha256.Sum256(plaintext)
	rekeyed, err := sealEnvelope(l.master, orgID, targetVersion, plaintext)
	if err != nil {
		return 0, err
	}
	temporary := path + ".rekey.tmp"
	if err := l.writeFile(temporary, rekeyed); err != nil {
		return 0, err
	}
	written, err := os.ReadFile(temporary)
	if err != nil {
		_ = os.Remove(temporary)
		return 0, fmt.Errorf("read rekeyed content object: %w", err)
	}
	verified, version, err := openEnvelope(l.master, orgID, written)
	if err != nil || version != targetVersion || sha256.Sum256(verified) != digest {
		_ = os.Remove(temporary)
		return 0, fmt.Errorf("content rekey verification failed")
	}
	if err := l.replaceFile(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return 0, err
	}
	return targetVersion, nil
}

func (l *Local) Delete(ctx context.Context, orgID, contentRef string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validOrgID(orgID) {
		return fmt.Errorf("invalid content organization")
	}
	id, _, err := parseRef(orgID, contentRef)
	if err != nil {
		return err
	}
	lock, err := lockSnapshot(l.directory, false)
	if err != nil {
		return fmt.Errorf("lock content snapshot: %w", err)
	}
	defer lock.unlock()
	path := filepath.Join(l.directory, orgHash(orgID), id+".enc")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete content object: %w", err)
	}
	return nil
}

func deriveKey(master []byte, orgID string) []byte {
	mac := hmac.New(sha256.New, master)
	_, _ = mac.Write([]byte(keyPrefix + orgID))
	return mac.Sum(nil)
}

func deriveKeyForVersion(master []byte, orgID string, version int) []byte {
	if version <= 1 {
		return deriveKey(master, orgID)
	}
	mac := hmac.New(sha256.New, master)
	_, _ = mac.Write([]byte(versionedKeyPrefix))
	var versionBytes [8]byte
	binary.BigEndian.PutUint64(versionBytes[:], uint64(version))
	_, _ = mac.Write(versionBytes[:])
	var orgBytes [8]byte
	binary.BigEndian.PutUint64(orgBytes[:], uint64(len(orgID)))
	_, _ = mac.Write(orgBytes[:])
	_, _ = mac.Write([]byte(orgID))
	return mac.Sum(nil)
}

func sealObject(master []byte, orgID string, version int, plaintext []byte) ([]byte, error) {
	if version == 1 {
		return sealLegacy(master, orgID, plaintext)
	}
	return sealEnvelope(master, orgID, version, plaintext)
}

func sealLegacy(master []byte, orgID string, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(deriveKey(master, orgID))
	if err != nil {
		return nil, fmt.Errorf("create content cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create content gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate content nonce: %w", err)
	}
	return append(nonce, gcm.Seal(nil, nonce, plaintext, []byte(orgID))...), nil
}

func sealEnvelope(master []byte, orgID string, version int, plaintext []byte) ([]byte, error) {
	if version <= 0 || version > maxKeyVersion {
		return nil, fmt.Errorf("invalid content key version")
	}
	block, err := aes.NewCipher(deriveKeyForVersion(master, orgID, version))
	if err != nil {
		return nil, fmt.Errorf("create content cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create content gcm: %w", err)
	}
	header := make([]byte, envelopeHeaderLen)
	copy(header, envelopeMagic)
	binary.BigEndian.PutUint32(header[len(envelopeMagic):], uint32(version))
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate content nonce: %w", err)
	}
	associated := make([]byte, 0, len(header)+len(orgID))
	associated = append(associated, header...)
	associated = append(associated, orgID...)
	ciphertext := gcm.Seal(nil, nonce, plaintext, associated)
	payload := make([]byte, 0, len(header)+len(nonce)+len(ciphertext))
	payload = append(payload, header...)
	payload = append(payload, nonce...)
	payload = append(payload, ciphertext...)
	return payload, nil
}

func openEnvelope(master []byte, orgID string, payload []byte) ([]byte, int, error) {
	version := 1
	header := []byte(nil)
	body := payload
	// Legacy v1 objects are raw nonce+ciphertext; new envelopes authenticate the header.
	if bytes.HasPrefix(payload, []byte(envelopeMagic)) {
		if len(payload) < envelopeHeaderLen {
			return nil, 0, errors.New("content envelope is truncated")
		}
		header = payload[:envelopeHeaderLen]
		parsed := binary.BigEndian.Uint32(header[len(envelopeMagic):])
		if parsed == 0 || parsed > uint32(maxKeyVersion) {
			return nil, 0, errors.New("invalid content key version")
		}
		version = int(parsed)
		body = payload[envelopeHeaderLen:]
	}
	block, err := aes.NewCipher(deriveKeyForVersion(master, orgID, version))
	if err != nil {
		return nil, 0, fmt.Errorf("create content cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, 0, fmt.Errorf("create content gcm: %w", err)
	}
	if len(body) < gcm.NonceSize() {
		return nil, 0, errors.New("content object is truncated")
	}
	associated := []byte(orgID)
	if header != nil {
		associated = make([]byte, 0, len(header)+len(orgID))
		associated = append(associated, header...)
		associated = append(associated, orgID...)
	}
	plaintext, err := gcm.Open(nil, body[:gcm.NonceSize()], body[gcm.NonceSize():], associated)
	if err != nil {
		return nil, 0, fmt.Errorf("decrypt content object: %w", err)
	}
	return plaintext, version, nil
}

func (l *Local) writeObjectAtomic(path string, payload []byte) error {
	temporary := path + ".tmp"
	if err := l.writeFile(temporary, payload); err != nil {
		return err
	}
	if err := l.replaceFile(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

func writeFileSynced(path string, payload []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("write content object: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fmt.Errorf("secure content object: %w", err)
	}
	if _, err := file.Write(payload); err != nil {
		_ = file.Close()
		return fmt.Errorf("write content object: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync content object: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close content object: %w", err)
	}
	return nil
}

func replaceFileSynced(temporary, path string) error {
	if err := os.Rename(temporary, path); err != nil {
		return fmt.Errorf("commit content object: %w", err)
	}
	return syncDirectory(path)
}

func syncDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open content directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync content directory: %w", err)
	}
	return nil
}

func orgHash(orgID string) string {
	digest := sha256.Sum256([]byte(orgID))
	return hex.EncodeToString(digest[:16])
}

func contentRef(orgID, id string, version int) string {
	return refPrefix + url.PathEscape(orgID) + "/" + id + "?v=" + fmt.Sprint(version)
}

func parseRef(orgID, contentRef string) (string, int, error) {
	if !strings.HasPrefix(contentRef, refPrefix) {
		return "", 0, errors.New("invalid content reference")
	}
	rest := strings.TrimPrefix(contentRef, refPrefix)
	parts := strings.SplitN(rest, "?", 2)
	segments := strings.Split(parts[0], "/")
	if len(segments) != 2 {
		return "", 0, errors.New("content reference does not belong to the organization")
	}
	decodedOrg, decodeErr := url.PathUnescape(segments[0])
	if decodeErr != nil || decodedOrg != orgID {
		return "", 0, errors.New("content reference does not belong to the organization")
	}
	id, err := hex.DecodeString(segments[1])
	if err != nil || len(id) != 16 {
		return "", 0, errors.New("invalid content object id")
	}
	version := 1
	if len(parts) == 2 {
		query := parts[1]
		if !strings.HasPrefix(query, "v=") {
			return "", 0, errors.New("invalid content key version")
		}
		digits := strings.TrimPrefix(query, "v=")
		if digits == "" {
			return "", 0, errors.New("invalid content key version")
		}
		for _, digit := range digits {
			if digit < '0' || digit > '9' {
				return "", 0, errors.New("invalid content key version")
			}
		}
		parsed, err := strconv.Atoi(digits)
		if err != nil || parsed <= 0 {
			return "", 0, errors.New("invalid content key version")
		}
		version = parsed
	}
	return segments[1], version, nil
}

// EncodeMasterKey accepts a 64-character hex key; production stores the key
// only in the process environment, never in the database or repository.
func EncodeMasterKey(value string) ([]byte, error) {
	key, err := base64.RawStdEncoding.DecodeString(strings.TrimSpace(value))
	if err == nil && len(key) == 32 {
		return key, nil
	}
	key, err = hex.DecodeString(strings.TrimSpace(value))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("content master key must be 32-byte hex or base64")
	}
	return key, nil
}

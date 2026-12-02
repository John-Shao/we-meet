package content

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

type ossTestServer struct {
	mu              sync.Mutex
	objects         map[string][]byte
	versioning      string
	forbidOverwrite bool
	authorization   string
	endpoint        string
	failDelete      bool
	deleteCalls     int
	putVersionID    string
	deleteMarker    bool
}

func newOSSTestServer(t *testing.T) (*ossTestServer, *oss.Client) {
	t.Helper()
	store := &ossTestServer{objects: map[string][]byte{}}
	server := httptest.NewServer(http.HandlerFunc(store.serveHTTP))
	store.endpoint = server.URL
	t.Cleanup(server.Close)
	client := oss.NewClient(oss.NewConfig().
		WithRegion("cn-hangzhou").
		WithEndpoint(server.URL).
		WithUsePathStyle(true).
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "secret")).
		WithHttpClient(server.Client()).
		WithDisableUploadCRC64Check(true).
		WithDisableDownloadCRC64Check(true).
		WithRetryMaxAttempts(1))
	return store, client
}

func (s *ossTestServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	s.authorization = r.Header.Get("Authorization")
	if r.URL.Query().Has("versioning") {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, "<VersioningConfiguration><Status>%s</Status></VersioningConfiguration>", s.versioning)
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.forbidOverwrite = r.Header.Get("x-oss-forbid-overwrite") == "true"
		if _, exists := s.objects[key]; exists && s.forbidOverwrite {
			writeOSSError(w, http.StatusConflict, "FileAlreadyExists")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeOSSError(w, http.StatusBadRequest, "InvalidRequest")
			return
		}
		s.objects[key] = body
		w.Header().Set("ETag", `"etag"`)
		if s.putVersionID != "" {
			w.Header().Set("x-oss-version-id", s.putVersionID)
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		body, exists := s.objects[key]
		if !exists {
			writeOSSError(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", `"etag"`)
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = w.Write(body)
	case http.MethodDelete:
		s.deleteCalls++
		if s.failDelete {
			writeOSSError(w, http.StatusInternalServerError, "InternalError")
			return
		}
		if s.deleteMarker {
			w.Header().Set("x-oss-delete-marker", "true")
			w.Header().Set("x-oss-version-id", "marker")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		delete(s.objects, key)
		if versionID := r.URL.Query().Get("versionId"); versionID != "" {
			w.Header().Set("x-oss-version-id", versionID)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeOSSError(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func writeOSSError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message><RequestId>test</RequestId></Error>", code, code)
}

func TestOSSRoundTripEncryptsAtRestAndIsolatesOrganizations(t *testing.T) {
	backend, client := newOSSTestServer(t)
	store, err := NewOSS(bytes.Repeat([]byte{31}, 32), OSSConfig{
		Bucket: "bucket", Prefix: "work/content", Region: "cn-hangzhou", Client: client,
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte(`{"goal":"真实 bucket 内容"}`)
	ref, err := store.Put(context.Background(), "org_a", plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if ref.Bytes != int64(len(plaintext)) || !strings.HasPrefix(ref.Hash, "sha256:") {
		t.Fatalf("ref = %#v", ref)
	}
	if !backend.forbidOverwrite {
		t.Fatal("create-only upload did not set x-oss-forbid-overwrite")
	}
	got, err := store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("content = %q, %v", got, err)
	}
	for _, object := range backend.objects {
		if bytes.Contains(object, plaintext) {
			t.Fatal("plaintext was stored in the bucket")
		}
		if bytes.HasPrefix(object, []byte(envelopeMagic)) {
			t.Fatal("default v1 object changed the legacy wire format")
		}
	}
	if _, err := store.Get(context.Background(), "org_b", ref.ContentRef); err == nil {
		t.Fatal("cross-organization reference was accepted")
	}
	id, _, err := parseRef("org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	key := store.objectKey("org_a", id)
	if _, err := client.PutObject(context.Background(), &oss.PutObjectRequest{
		Bucket: oss.Ptr("bucket"), Key: oss.Ptr(key), Body: strings.NewReader("overwrite"),
		ForbidOverwrite: oss.Ptr("true"),
	}); err == nil {
		t.Fatal("colliding create-only upload was accepted")
	}
	got, err = store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("colliding upload changed content: %q, %v", got, err)
	}
	if err := store.Delete(context.Background(), "org_a", ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), "org_a", ref.ContentRef); err == nil {
		t.Fatal("deleted object remained readable")
	}
	if err := store.Delete(context.Background(), "org_a", ref.ContentRef); err != nil {
		t.Fatalf("idempotent delete: %v", err)
	}
}

func TestOSSRekeyFailsClosed(t *testing.T) {
	_, client := newOSSTestServer(t)
	store, err := NewOSS(bytes.Repeat([]byte{32}, 32), OSSConfig{Bucket: "bucket", Region: "cn-hangzhou", Client: client}, 2)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("versioned content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 3); !errors.Is(err, ErrOSSRekeyUnsupported) {
		t.Fatalf("rekey error = %v", err)
	}
	got, err := store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, []byte("versioned content")) {
		t.Fatalf("content after rejected rekey = %q, %v", got, err)
	}
}

func TestOSSDefaultClientUsesV4(t *testing.T) {
	backend, _ := newOSSTestServer(t)
	t.Setenv("OSS_ACCESS_KEY_ID", "test")
	t.Setenv("OSS_ACCESS_KEY_SECRET", "secret")
	if _, err := NewOSS(bytes.Repeat([]byte{35}, 32), OSSConfig{
		Bucket: "bucket", Region: "cn-hangzhou", Endpoint: backend.endpoint, PathStyle: true, DisableCRC64: true,
	}, 1); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(backend.authorization, "OSS4-HMAC-SHA256 ") {
		t.Fatalf("OSS authorization = %q", backend.authorization)
	}
}

func TestOSSRejectsVersionedBuckets(t *testing.T) {
	backend, client := newOSSTestServer(t)
	for _, status := range []string{"Enabled", "Suspended"} {
		backend.versioning = status
		if _, err := NewOSS(bytes.Repeat([]byte{33}, 32), OSSConfig{Bucket: "bucket", Region: "cn-hangzhou", Client: client}, 1); err == nil {
			t.Fatalf("versioning status %s was accepted", status)
		}
	}
}

func TestOSSRejectsVersioningEnabledAfterStartup(t *testing.T) {
	backend, client := newOSSTestServer(t)
	store, err := NewOSS(bytes.Repeat([]byte{36}, 32), OSSConfig{Bucket: "bucket", Region: "cn-hangzhou", Client: client}, 1)
	if err != nil {
		t.Fatal(err)
	}
	backend.putVersionID = "version-1"
	if _, err := store.Put(context.Background(), "org_a", []byte("versioned after startup")); err == nil {
		t.Fatal("versioned put was accepted")
	}
	if len(backend.objects) != 0 {
		t.Fatal("versioned put cleanup left an object behind")
	}
	backend.putVersionID = ""
	ref, err := store.Put(context.Background(), "org_a", []byte("delete marker content"))
	if err != nil {
		t.Fatal(err)
	}
	backend.deleteMarker = true
	if err := store.Delete(context.Background(), "org_a", ref.ContentRef); err == nil {
		t.Fatal("delete marker was reported as permanent deletion")
	}
}

func TestOSSConfigurationFailsClosed(t *testing.T) {
	master := bytes.Repeat([]byte{34}, 32)
	for _, cfg := range []OSSConfig{
		{Bucket: ""},
		{Bucket: "bucket", Endpoint: "http://example.com"},
		{Bucket: "bucket", Endpoint: "https://user:pass@example.com"},
		{Bucket: "bucket", Prefix: "../escape"},
		{Bucket: "bucket", Prefix: "double//slash"},
		{Bucket: "bucket"},
	} {
		if _, err := NewOSS(master, cfg, 1); err == nil {
			t.Fatalf("config %#v was accepted", cfg)
		}
	}
	if _, err := NewOSS(master[:31], OSSConfig{Bucket: "bucket", Region: "cn-hangzhou"}, 1); err == nil {
		t.Fatal("short master key was accepted")
	}
}

func TestReadOSSCredentialsRejectsConflictingAliases(t *testing.T) {
	for _, body := range []string{
		"[default]\naws_access_key_id=id-a\noss_access_key_id=id-b\naws_secret_access_key=secret\n",
		"[default]\naws_access_key_id=id\naws_secret_access_key=secret-a\noss_access_key_secret=secret-b\n",
		"[default]\naws_access_key_id=id\naws_secret_access_key=secret\naws_session_token=token-a\noss_access_key_session_token=token-b\n",
	} {
		path := filepath.Join(t.TempDir(), "credentials")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := readOSSCredentials(path); err == nil {
			t.Fatalf("conflicting aliases were accepted: %q", body)
		}
	}
}

func TestReadOSSCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials")
	content := "[default]\naws_access_key_id = test-id\naws_secret_access_key = test-secret\naws_session_token = test-token\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	id, secret, token, err := readOSSCredentials(path)
	if err != nil || id != "test-id" || secret != "test-secret" || token != "test-token" {
		t.Fatalf("credentials did not match fixture values: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := readOSSCredentials(path); err == nil {
			t.Fatal("broad credentials file permissions were accepted")
		}
	}
}

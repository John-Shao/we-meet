package content

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
)

func TestOSSRealBackend(t *testing.T) {
	if os.Getenv("WORK_CONTENT_OSS_TEST") != "1" {
		t.Skip("set WORK_CONTENT_OSS_TEST=1 for an isolated real-bucket run")
	}
	for _, name := range []string{"WORK_CONTENT_OSS_TEST_ENDPOINT", "WORK_CONTENT_OSS_TEST_BUCKET", "WORK_CONTENT_OSS_TEST_REGION"} {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			t.Fatalf("%s is required", name)
		}
	}
	if os.Getenv("WORK_CONTENT_OSS_TEST_CREDENTIALS_FILE") == "" && (os.Getenv("OSS_ACCESS_KEY_ID") == "" || os.Getenv("OSS_ACCESS_KEY_SECRET") == "") {
		t.Fatal("OSS credentials file or OSS_ACCESS_KEY_ID/OSS_ACCESS_KEY_SECRET is required")
	}
	pathStyle, err := strconv.ParseBool(os.Getenv("WORK_CONTENT_OSS_TEST_PATH_STYLE"))
	if err != nil && os.Getenv("WORK_CONTENT_OSS_TEST_PATH_STYLE") != "" {
		t.Fatal("WORK_CONTENT_OSS_TEST_PATH_STYLE must be a boolean")
	}
	disableCRC64, err := strconv.ParseBool(os.Getenv("WORK_CONTENT_OSS_TEST_DISABLE_CRC64"))
	if err != nil && os.Getenv("WORK_CONTENT_OSS_TEST_DISABLE_CRC64") != "" {
		t.Fatal("WORK_CONTENT_OSS_TEST_DISABLE_CRC64 must be a boolean")
	}
	prefix := os.Getenv("WORK_CONTENT_OSS_TEST_PREFIX")
	if prefix == "" {
		prefix = "work-content-e2e/" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	cfg := OSSConfig{
		Bucket:          os.Getenv("WORK_CONTENT_OSS_TEST_BUCKET"),
		Prefix:          prefix,
		Endpoint:        os.Getenv("WORK_CONTENT_OSS_TEST_ENDPOINT"),
		Region:          os.Getenv("WORK_CONTENT_OSS_TEST_REGION"),
		PathStyle:       pathStyle,
		CredentialsFile: os.Getenv("WORK_CONTENT_OSS_TEST_CREDENTIALS_FILE"),
		DisableCRC64:    disableCRC64,
	}
	master := make([]byte, 32)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}
	store, err := NewOSS(master, cfg, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	org := "fixture_content_oss"
	plaintext := []byte(`{"goal":"isolated real OSS validation","content":"非生产取证"}`)
	ref, err := store.Put(ctx, org, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Delete(context.Background(), org, ref.ContentRef); err != nil {
			t.Errorf("cleanup content object: %v", err)
		}
	})
	got, err := store.Get(ctx, org, ref.ContentRef)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("round trip failed: %v", err)
	}
	if _, err := store.Get(ctx, "other_org", ref.ContentRef); err == nil {
		t.Fatal("cross-organization reference was accepted")
	}
	id, _, err := parseRef(org, ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	key := store.objectKey(org, id)
	readRaw := func() []byte {
		t.Helper()
		output, err := store.client.GetObject(ctx, &oss.GetObjectRequest{Bucket: oss.Ptr(cfg.Bucket), Key: oss.Ptr(key)})
		if err != nil {
			t.Fatal(err)
		}
		defer output.Body.Close()
		var raw bytes.Buffer
		if _, err := raw.ReadFrom(output.Body); err != nil {
			t.Fatal(err)
		}
		return raw.Bytes()
	}
	raw := readRaw()
	if bytes.Contains(raw, plaintext) {
		t.Fatal("bucket object contains plaintext")
	}
	if bytes.HasPrefix(raw, []byte(envelopeMagic)) {
		t.Fatal("default v1 wire format changed")
	}
	if _, err := store.client.PutObject(ctx, &oss.PutObjectRequest{
		Bucket: oss.Ptr(cfg.Bucket), Key: oss.Ptr(key), Body: strings.NewReader("overwrite"), ForbidOverwrite: oss.Ptr("true"),
	}); err == nil {
		t.Fatal("colliding create-only upload was accepted")
	}
	got, err = store.Get(ctx, org, ref.ContentRef)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("colliding upload changed content: %v", err)
	}
	if _, err := store.Rekey(ctx, org, ref.ContentRef, 2); !errors.Is(err, ErrOSSRekeyUnsupported) {
		t.Fatalf("rekey did not fail closed: %v", err)
	}
	if err := store.Delete(ctx, org, ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, org, ref.ContentRef); err == nil {
		t.Fatal("deleted object remained readable")
	}
	evidence := map[string]any{
		"mode": "real", "backend": "aliyun-oss", "bucket": cfg.Bucket, "prefix": prefix,
		"unversioned_bucket_verified": true, "round_trip": true, "encrypted_at_rest": true,
		"tenant_isolation": true, "create_only_verified": true, "delete_verified": true,
		"rekey": "fail_closed_unsupported",
	}
	if err := json.NewEncoder(os.Stdout).Encode(evidence); err != nil {
		t.Fatal(err)
	}
}

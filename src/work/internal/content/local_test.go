package content

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLocalRoundTripAndTenantIsolation(t *testing.T) {
	store, err := NewLocal(bytes.Repeat([]byte{7}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte(`{"goal":"中文目标","background":"背景"}`)
	ref, err := store.Put(context.Background(), "org_a", plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if ref.Bytes != int64(len(plaintext)) || len(ref.Hash) != len("sha256:")+64 {
		t.Fatalf("ref = %#v", ref)
	}
	got, err := store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("plaintext = %q", got)
	}
	if _, err := store.Get(context.Background(), "org_b", ref.ContentRef); err == nil {
		t.Fatal("cross-organization content reference was accepted")
	}
}

func TestLocalDefaultVersionKeepsLegacyWireFormat(t *testing.T) {
	directory := t.TempDir()
	master := bytes.Repeat([]byte{29}, 32)
	store, err := NewLocal(master, directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte("legacy wire content")
	ref, err := store.Put(context.Background(), "org_a", plaintext)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := parseRef("org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(filepath.Join(directory, orgHash("org_a"), id+".enc"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(payload, []byte(envelopeMagic)) {
		t.Fatal("default v1 object changed the legacy wire format")
	}
	block, err := aes.NewCipher(deriveKey(master, "org_a"))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) < gcm.NonceSize() {
		t.Fatal("legacy object is truncated")
	}
	decrypted, err := gcm.Open(nil, payload[:gcm.NonceSize()], payload[gcm.NonceSize():], []byte("org_a"))
	if err != nil || !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("legacy wire decryption = %q, %v", decrypted, err)
	}
	if version := objectVersion(t, payload); version != 1 {
		t.Fatalf("default object version = %d, want 1", version)
	}
}

func TestLocalReadsLegacyV1Envelope(t *testing.T) {
	directory := t.TempDir()
	master := bytes.Repeat([]byte{17}, 32)
	orgID := "org_a"
	id := strings.Repeat("ab", 16)
	plaintext := []byte("legacy content")
	block, err := aes.NewCipher(deriveKey(master, orgID))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := bytes.Repeat([]byte{3}, gcm.NonceSize())
	payload := append(nonce, gcm.Seal(nil, nonce, plaintext, []byte(orgID))...)
	path := filepath.Join(directory, orgHash(orgID), id+".enc")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocal(master, directory, 2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(context.Background(), orgID, contentRef(orgID, id, 1))
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("legacy content = %q, %v", got, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if version, err := store.Rekey(context.Background(), orgID, contentRef(orgID, id, 1), 2); err != nil || version != 2 {
		t.Fatalf("legacy rekey version = %d, %v", version, err)
	}
	payload, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := envelopeVersion(t, payload); got != 2 {
		t.Fatalf("legacy rekeyed envelope version = %d, want 2", got)
	}
}

func TestLocalRekeyUsesAuthenticatedEnvelopeVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exclusive locking fails closed on Windows")
	}
	directory := t.TempDir()
	master := bytes.Repeat([]byte{18}, 32)
	plaintext := []byte("versioned content")
	store, err := NewLocal(master, directory, 2)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", plaintext)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := parseRef("org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, orgHash("org_a"), id+".enc")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := envelopeVersion(t, payload); got != 2 {
		t.Fatalf("initial envelope version = %d, want 2", got)
	}
	version, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 3)
	if err != nil || version != 3 {
		t.Fatalf("rekey version = %d, %v", version, err)
	}
	payload, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := envelopeVersion(t, payload); got != 3 {
		t.Fatalf("rekeyed envelope version = %d, want 3", got)
	}
	reopened, err := NewLocal(master, directory, 3)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("content after rekey = %q, %v", got, err)
	}
	if version, err := reopened.Rekey(context.Background(), "org_a", ref.ContentRef, 3); err != nil || version != 3 {
		t.Fatalf("idempotent rekey version = %d, %v", version, err)
	}
	if _, err := reopened.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err == nil {
		t.Fatal("key version downgrade was accepted")
	}
}

func TestLocalRejectsTamperedEnvelopeHeader(t *testing.T) {
	directory := t.TempDir()
	master := bytes.Repeat([]byte{19}, 32)
	store, err := NewLocal(master, directory, 2)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("authenticated header"))
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := parseRef("org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, orgHash("org_a"), id+".enc")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(payload[len(envelopeMagic):envelopeHeaderLen], 3)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), "org_a", ref.ContentRef); err == nil {
		t.Fatal("tampered envelope header was accepted")
	}
}

func TestLocalRekeyCrashTempDoesNotReplaceCommittedObject(t *testing.T) {
	directory := t.TempDir()
	store, err := NewLocal(bytes.Repeat([]byte{20}, 32), directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("committed content"))
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := parseRef("org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, orgHash("org_a"), id+".enc.rekey.tmp"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, []byte("committed content")) {
		t.Fatalf("content after rekey crash temp = %q, %v", got, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if version, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err != nil || version != 2 {
		t.Fatalf("rekey retry after crash temp = %d, %v", version, err)
	}
	got, err = store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, []byte("committed content")) {
		t.Fatalf("content after rekey retry = %q, %v", got, err)
	}
}

func TestLocalRekeyFaultsPreserveOrConvergeTheObject(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exclusive locking fails closed on Windows")
	}
	newStore := func(t *testing.T) (*Local, Ref, string) {
		t.Helper()
		directory := t.TempDir()
		store, err := NewLocal(bytes.Repeat([]byte{28}, 32), directory, 1)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := store.Put(context.Background(), "org_a", []byte("fault content"))
		if err != nil {
			t.Fatal(err)
		}
		id, _, err := parseRef("org_a", ref.ContentRef)
		if err != nil {
			t.Fatal(err)
		}
		return store, ref, filepath.Join(directory, orgHash("org_a"), id+".enc")
	}
	assertVersion := func(t *testing.T, path string, want int) {
		t.Helper()
		payload, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := objectVersion(t, payload); got != want {
			t.Fatalf("envelope version = %d, want %d", got, want)
		}
	}

	t.Run("verification failure", func(t *testing.T) {
		store, ref, path := newStore(t)
		store.writeFile = func(name string, payload []byte) error {
			if err := writeFileSynced(name, payload); err != nil {
				return err
			}
			written, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			written[len(written)-1] ^= 0xff
			return os.WriteFile(name, written, 0o600)
		}
		if _, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err == nil {
			t.Fatal("corrupted rekey temp was accepted")
		}
		assertVersion(t, path, 1)
		got, err := store.Get(context.Background(), "org_a", ref.ContentRef)
		if err != nil || !bytes.Equal(got, []byte("fault content")) {
			t.Fatalf("content after verification failure = %q, %v", got, err)
		}
	})

	t.Run("rename failure", func(t *testing.T) {
		store, ref, path := newStore(t)
		store.replaceFile = func(string, string) error { return errors.New("injected rename failure") }
		if _, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err == nil {
			t.Fatal("rename failure was ignored")
		}
		assertVersion(t, path, 1)
	})

	t.Run("post rename error retry", func(t *testing.T) {
		store, ref, path := newStore(t)
		store.syncDir = func(string) error { return errors.New("injected directory sync failure") }
		store.replaceFile = func(temporary, destination string) error {
			if err := os.Rename(temporary, destination); err != nil {
				return err
			}
			return store.syncDir(destination)
		}
		if _, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err == nil {
			t.Fatal("post-rename failure was ignored")
		}
		assertVersion(t, path, 2)
		if _, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err == nil {
			t.Fatal("idempotent retry did not establish directory durability")
		}
		store.syncDir = syncDirectory
		store.replaceFile = replaceFileSynced
		if version, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err != nil || version != 2 {
			t.Fatalf("retry after post-rename failure = %d, %v", version, err)
		}
	})
}

func objectVersion(t *testing.T, payload []byte) int {
	t.Helper()
	if !bytes.HasPrefix(payload, []byte(envelopeMagic)) {
		return 1
	}
	return envelopeVersion(t, payload)
}

func envelopeVersion(t *testing.T, payload []byte) int {
	t.Helper()
	if len(payload) < envelopeHeaderLen || !bytes.HasPrefix(payload, []byte(envelopeMagic)) {
		t.Fatal("content envelope header is missing")
	}
	return int(binary.BigEndian.Uint32(payload[len(envelopeMagic):envelopeHeaderLen]))
}

func TestExclusiveSnapshotLockBlocksContentWrites(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory flock is exercised by the Linux backup path")
	}
	directory := t.TempDir()
	store, err := NewLocal(bytes.Repeat([]byte{9}, 32), directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lockSnapshot(directory, true)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		_, err := store.Put(context.Background(), "org_snapshot", []byte("answer"))
		done <- err
	}()
	<-started
	select {
	case err := <-done:
		t.Fatalf("write completed during an exclusive snapshot: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	lock.unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("write did not resume after the snapshot lock was released")
	}
}

func TestExclusiveSnapshotLockBlocksRekey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exclusive locking fails closed on Windows")
	}
	directory := t.TempDir()
	store, err := NewLocal(bytes.Repeat([]byte{23}, 32), directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("locked content"))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lockSnapshot(directory, true)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("rekey completed during an exclusive snapshot: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	lock.unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rekey did not resume after the snapshot lock was released")
	}
}

func TestLocalConcurrentRekeyIsSerialized(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exclusive locking fails closed on Windows")
	}
	store, err := NewLocal(bytes.Repeat([]byte{24}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("concurrent content"))
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	results := make(chan error, workers)
	for index := 0; index < workers; index++ {
		go func() {
			_, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2)
			results <- err
		}()
	}
	for index := 0; index < workers; index++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, []byte("concurrent content")) {
		t.Fatalf("content after concurrent rekey = %q, %v", got, err)
	}
}

func TestLocalRekeyFailsClosedWithoutExclusiveLock(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows has no exclusive snapshot lock")
	}
	store, err := NewLocal(bytes.Repeat([]byte{25}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("windows content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err == nil {
		t.Fatal("rekey succeeded without an exclusive snapshot lock")
	}
}

func TestLocalRejectsTamperedObjectAndDeletes(t *testing.T) {
	directory := t.TempDir()
	store, err := NewLocal(bytes.Repeat([]byte{9}, 32), directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("secret text"))
	if err != nil {
		t.Fatal(err)
	}
	var path string
	if err := filepath.Walk(directory, func(candidate string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			path = candidate
		}
		return err
	}); err != nil || path == "" {
		t.Fatalf("content file not found: %v", err)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	payload[len(payload)-1] ^= 0xff
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), "org_a", ref.ContentRef); err == nil {
		t.Fatal("tampered content was accepted")
	}
	if err := store.Delete(context.Background(), "org_a", ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), "org_a", ref.ContentRef); err == nil {
		t.Fatal("deleted content was readable")
	}
}

func TestLocalPersistsAcrossReopen(t *testing.T) {
	directory := t.TempDir()
	master := bytes.Repeat([]byte{11}, 32)
	plaintext := []byte("persistent task body")
	var retained, deleted Ref
	{
		store, err := NewLocal(master, directory, 1)
		if err != nil {
			t.Fatal(err)
		}
		retained, err = store.Put(context.Background(), "org_a", plaintext)
		if err != nil {
			t.Fatal(err)
		}
		deleted, err = store.Put(context.Background(), "org_a", []byte("deleted body"))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Delete(context.Background(), "org_a", deleted.ContentRef); err != nil {
			t.Fatal(err)
		}
	}

	reopened, err := NewLocal(master, directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get(context.Background(), "org_a", retained.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("plaintext after reopen = %q", got)
	}
	if _, err := reopened.Get(context.Background(), "org_a", deleted.ContentRef); err == nil {
		t.Fatal("deleted content became readable after reopen")
	}
	if _, err := reopened.Get(context.Background(), "org_b", retained.ContentRef); err == nil {
		t.Fatal("cross-organization content reference was accepted after reopen")
	}
	id, _, err := parseRef("org_a", retained.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(filepath.Join(directory, orgHash("org_a"), id+".enc"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, plaintext) {
		t.Fatal("plaintext was stored in the content object")
	}
}

func TestLocalReopenRejectsWrongMaster(t *testing.T) {
	directory := t.TempDir()
	master := bytes.Repeat([]byte{13}, 32)
	store, err := NewLocal(master, directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte("master-bound content")
	ref, err := store.Put(context.Background(), "org_a", plaintext)
	if err != nil {
		t.Fatal(err)
	}

	wrongMaster, err := NewLocal(bytes.Repeat([]byte{14}, 32), directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrongMaster.Get(context.Background(), "org_a", ref.ContentRef); err == nil {
		t.Fatal("content decrypted with the wrong master key after reopen")
	}
	got, err := store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("correct-master read after failed unlock = %q, %v", got, err)
	}
}

func TestEncodeMasterKeyAcceptsHexAndBase64(t *testing.T) {
	raw := bytes.Repeat([]byte{3}, 32)
	hexValue := "0303030303030303030303030303030303030303030303030303030303030303"
	if got, err := EncodeMasterKey(hexValue); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("hex = %x, %v", got, err)
	}
	if got, err := EncodeMasterKey(base64.RawStdEncoding.EncodeToString(raw)); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("base64 = %x, %v", got, err)
	}
	if _, err := EncodeMasterKey("short"); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestVersionedKeyDerivationIsDomainSeparated(t *testing.T) {
	master := bytes.Repeat([]byte{22}, 32)
	if bytes.Equal(deriveKey(master, "v2:org_a"), deriveKeyForVersion(master, "org_a", 2)) {
		t.Fatal("legacy and versioned key domains collided")
	}
	if bytes.Equal(deriveKeyForVersion(master, "org_a", 2), deriveKeyForVersion(master, "org_a", 3)) {
		t.Fatal("key versions shared a derived key")
	}
	if bytes.Equal(deriveKeyForVersion(master, "org_a", 2), deriveKeyForVersion(master, "org_b", 2)) {
		t.Fatal("organizations shared a derived key")
	}
}

func TestLocalRejectsInvalidKeyVersion(t *testing.T) {
	master := bytes.Repeat([]byte{21}, 32)
	if _, err := NewLocal(master, t.TempDir(), maxKeyVersion+1); err == nil {
		t.Fatal("oversized content key version was accepted")
	}
	store, err := NewLocal(master, t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if store.keyVersion != 1 {
		t.Fatalf("default key version = %d, want 1", store.keyVersion)
	}
}

func TestLocalObjectModeRemainsPrivateAfterRekey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows rekey fails closed without exclusive locking")
	}
	directory := t.TempDir()
	store, err := NewLocal(bytes.Repeat([]byte{27}, 32), directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("private content"))
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := parseRef("org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, orgHash("org_a"), id+".enc")
	assertMode := func() {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("content mode = %o, want 600", info.Mode().Perm())
		}
	}
	assertMode()
	if _, err := store.Rekey(context.Background(), "org_a", ref.ContentRef, 2); err != nil {
		t.Fatal(err)
	}
	assertMode()
}

func TestLocalRejectsNULOrganization(t *testing.T) {
	store, err := NewLocal(bytes.Repeat([]byte{26}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), "org\x00a", []byte("content")); err == nil {
		t.Fatal("NUL organization was accepted")
	}
	if _, err := store.Get(context.Background(), "org\x00a", "content://work/org%00a/"+strings.Repeat("a", 32)+"?v=1"); err == nil {
		t.Fatal("NUL organization was accepted for reads")
	}
	if _, err := store.Rekey(context.Background(), "org\x00a", "content://work/org%00a/"+strings.Repeat("a", 32)+"?v=1", 2); err == nil {
		t.Fatal("NUL organization was accepted for rekey")
	}
	if err := store.Delete(context.Background(), "org\x00a", "content://work/org%00a/"+strings.Repeat("a", 32)+"?v=1"); err == nil {
		t.Fatal("NUL organization was accepted for deletion")
	}
}

func TestLocalDeleteIsIdempotent(t *testing.T) {
	store, err := NewLocal(bytes.Repeat([]byte{15}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("delete once"))
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := store.Delete(context.Background(), "org_a", ref.ContentRef); err != nil {
			t.Fatalf("delete attempt %d: %v", attempt+1, err)
		}
	}
	if _, err := store.Get(context.Background(), "org_a", ref.ContentRef); err == nil {
		t.Fatal("deleted content remained readable")
	}
}

func TestLocalRefDecodingMatchesLifecycleRegistry(t *testing.T) {
	store, err := NewLocal(bytes.Repeat([]byte{30}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("escaped org content"))
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := parseRef("org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	for _, contentRef := range []string{
		"content://work/org%5fa/" + id + "?v=1",
		"content://work/org%5Fa/" + id + "?v=1",
	} {
		got, err := store.Get(context.Background(), "org_a", contentRef)
		if err != nil || !bytes.Equal(got, []byte("escaped org content")) {
			t.Fatalf("decoded ref %q = %q, %v", contentRef, got, err)
		}
	}
	unicodeRef, err := store.Put(context.Background(), "组织", []byte("unicode org content"))
	if err != nil {
		t.Fatal(err)
	}
	unicodeID, _, err := parseRef("组织", unicodeRef.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(context.Background(), "组织", "content://work/组织/"+unicodeID+"?v=1")
	if err != nil || !bytes.Equal(got, []byte("unicode org content")) {
		t.Fatalf("raw UTF-8 org ref = %q, %v", got, err)
	}
}

func TestLocalRejectsMalformedRefs(t *testing.T) {
	validID := strings.Repeat("a", 32)
	cases := []string{
		"",
		"file:///tmp/object",
		"content://work/org_b/" + validID + "?v=1",
		"content://work/org_a/short?v=1",
		"content://work/org_a/" + strings.Repeat("z", 32) + "?v=1",
		"content://work/org_a/" + validID + "?v=0",
		"content://work/org_a/" + validID + "?v=-1",
		"content://work/org_a/" + validID + "?v=1&extra=2",
		"content://work/org_a/" + validID + "/extra?v=1",
	}
	for _, contentRef := range cases {
		if _, _, err := parseRef("org_a", contentRef); err == nil {
			t.Errorf("malformed content reference accepted: %q", contentRef)
		}
	}
}

func TestLocalCrashTemporaryFileIsNotReadable(t *testing.T) {
	directory := t.TempDir()
	store, err := NewLocal(bytes.Repeat([]byte{16}, 32), directory, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(context.Background(), "org_a", []byte("committed body"))
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := parseRef("org_a", ref.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, orgHash("org_a"), id+".enc.tmp"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(context.Background(), "org_a", ref.ContentRef)
	if err != nil || !bytes.Equal(got, []byte("committed body")) {
		t.Fatalf("committed content after crash temp = %q, %v", got, err)
	}
}

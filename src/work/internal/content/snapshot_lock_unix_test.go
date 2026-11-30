//go:build unix

package content

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func TestExclusiveSnapshotLockBlocksContentWrites(t *testing.T) {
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

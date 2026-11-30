//go:build unix

package content

import (
	"os"
	"syscall"
)

type snapshotLock struct {
	file *os.File
}

// The backup takes an exclusive directory lock; writers take a shared lock so
// the archive cannot observe a half-written or disappearing object set.
func lockSnapshot(directory string, exclusive bool) (snapshotLock, error) {
	file, err := os.Open(directory)
	if err != nil {
		return snapshotLock{}, err
	}
	operation := syscall.LOCK_SH
	if exclusive {
		operation = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(file.Fd()), operation); err != nil {
		_ = file.Close()
		return snapshotLock{}, err
	}
	return snapshotLock{file: file}, nil
}

func (lock snapshotLock) unlock() {
	_ = syscall.Flock(int(lock.file.Fd()), syscall.LOCK_UN)
	_ = lock.file.Close()
}

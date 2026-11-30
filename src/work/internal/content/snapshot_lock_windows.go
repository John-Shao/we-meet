//go:build !unix

package content

import "errors"

type snapshotLock struct{}

func lockSnapshot(_ string, exclusive bool) (snapshotLock, error) {
	if exclusive {
		return snapshotLock{}, errors.New("exclusive content snapshot locking is unavailable on this platform")
	}
	return snapshotLock{}, nil
}

func (snapshotLock) unlock() {}

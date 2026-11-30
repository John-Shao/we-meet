//go:build !unix

package content

type snapshotLock struct{}

func lockSnapshot(string, bool) (snapshotLock, error) {
	return snapshotLock{}, nil
}

func (snapshotLock) unlock() {}

package config

import (
	"errors"

	"github.com/gofrs/flock"
)

// TryLocked runs f while holding the lock file at path, unless another
// process holds it: then f is skipped and TryLocked returns nil, so a caller
// never waits on another Bits doing the same work. It does not create the
// lock's folder.
func TryLocked(path string, f func() error) (err error) {
	lock := flock.New(path)
	locked, err := lock.TryLock()
	if err != nil {
		return pathError("lock", path, err)
	}
	if !locked {
		return nil
	}
	defer func() {
		if unlockErr := lock.Unlock(); unlockErr != nil {
			err = errors.Join(err, pathError("unlock", path, unlockErr))
		}
	}()
	return f()
}

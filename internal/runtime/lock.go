package runtime

import (
	"strconv"

	"github.com/gofrs/flock"

	"twitchdropsminergo/internal/i18n"
)

var ErrAlreadyRunning = i18n.Error("runtime.already_running")

type InstanceLock struct {
	lock *flock.Flock
}

func AcquireInstanceLock(path string) (*InstanceLock, error) {
	fileLock := flock.New(path)
	locked, err := fileLock.TryLock()
	if err != nil {
		return nil, i18n.Error("runtime.acquire_lock_failed", "path", strconv.Quote(path), "error", err)
	}
	if !locked {
		return nil, ErrAlreadyRunning
	}

	return &InstanceLock{lock: fileLock}, nil
}

func (l *InstanceLock) Close() error {
	if l == nil || l.lock == nil {
		return nil
	}

	unlockErr := l.lock.Unlock()
	closeErr := l.lock.Close()

	if unlockErr != nil {
		return i18n.Error("runtime.release_lock_failed", "path", strconv.Quote(l.lock.Path()), "error", unlockErr)
	}
	if closeErr != nil {
		return i18n.Error("runtime.close_lock_failed", "path", strconv.Quote(l.lock.Path()), "error", closeErr)
	}

	return nil
}

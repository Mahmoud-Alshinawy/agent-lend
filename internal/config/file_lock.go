package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// LockWait is how long LockFile callers normally wait. The holders only read
// and write one small file, so a longer wait means something is stuck.
const LockWait = 5 * time.Second

// ErrLockTimeout means another process kept a file locked for too long.
var ErrLockTimeout = errors.New("another agent-lend process is using it; try again in a moment")

var errLockBusy = errors.New("lock is held")

// LockFile takes the exclusive lock that guards path against other processes
// and other goroutines, waiting at most wait. The lock lives in path+".lock"
// because path itself is replaced on every save. The OS drops it when the
// holder exits, so a crash never leaves it behind.
//
// The lock is not reentrant: locking the same path again before unlock fails
// with ErrLockTimeout.
func LockFile(path string, wait time.Duration) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), DirPerm); err != nil {
		return nil, fmt.Errorf("lock %q: %w", path, err)
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, SecretFilePerm)
	if err != nil {
		return nil, fmt.Errorf("lock %q: %w", path, err)
	}
	deadline := time.Now().Add(wait)
	for {
		err := tryLock(f)
		if err == nil {
			return func() {
				_ = unlockFile(f)
				_ = f.Close()
			}, nil
		}
		if errors.Is(err, errLockBusy) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		_ = f.Close()
		if errors.Is(err, errLockBusy) {
			err = ErrLockTimeout
		}
		return nil, fmt.Errorf("lock %q: %w", path, err)
	}
}

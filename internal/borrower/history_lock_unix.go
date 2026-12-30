//go:build !windows

package borrower

import (
	"os"
	"path/filepath"
	"syscall"

	"github.com/agent-lend/agent-lend/internal/config"
)

func acquireHistoryLock(lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), config.DirPerm); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, config.SecretFilePerm)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

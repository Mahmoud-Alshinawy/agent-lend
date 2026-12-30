//go:build windows

package borrower

import (
	"os"
	"path/filepath"

	"github.com/agent-lend/agent-lend/internal/config"
	"golang.org/x/sys/windows"
)

func acquireHistoryLock(lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), config.DirPerm); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, config.SecretFilePerm)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		var uol windows.Overlapped
		_ = windows.UnlockFileEx(h, 0, 1, 0, &uol)
		_ = f.Close()
	}, nil
}

//go:build unix

package lender

import (
	"errors"
	"os"
	"syscall"
)

// ownedPrivateDir reports whether info is owned by the current user with mode 0700.
func ownedPrivateDir(_ string, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && info.Mode().Perm() == 0o700
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

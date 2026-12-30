//go:build !windows

package config

import "os"

// makePrivateDir creates dir with mode 0700 if it is missing.
func makePrivateDir(dir string) error { return os.MkdirAll(dir, DirPerm) }

// DirIsPrivate reports whether only the current user can use dir.
func DirIsPrivate(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	return info.Mode().Perm()&0o077 == 0, nil
}

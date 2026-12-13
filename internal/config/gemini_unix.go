//go:build !windows

package config

// Atomic secret files are created with mode 0600 before the first write.
func protectGemini(b []byte) ([]byte, error)   { return b, nil }
func unprotectGemini(b []byte) ([]byte, error) { return b, nil }

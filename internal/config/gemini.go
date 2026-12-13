package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
)

var geminiKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{20,256}$`)

func (p Paths) geminiPath() string { return filepath.Join(p.ConfigDir, "gemini.key") }

func (p Paths) SaveGeminiKey(key []byte) error {
	if !geminiKeyPattern.Match(key) {
		return errors.New("invalid Gemini API key format")
	}
	protected, err := protectGemini(key)
	if err != nil {
		return errors.New("could not protect Gemini credential")
	}
	return WriteSecretFileAtomic(p.geminiPath(), protected)
}

func (p Paths) GeminiKey() (string, error) {
	if p.ConfigDir == "" {
		return "", os.ErrNotExist
	}
	path := p.geminiPath()
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Size() > 8192 || (runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0) {
		return "", errors.New("insecure or invalid Gemini credential file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	key, err := unprotectGemini(b)
	if err != nil || !geminiKeyPattern.Match(key) {
		return "", errors.New("invalid Gemini credential")
	}
	defer clear(key)
	return string(key), nil
}

func (p Paths) RemoveGeminiKey() error {
	err := os.Remove(p.geminiPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

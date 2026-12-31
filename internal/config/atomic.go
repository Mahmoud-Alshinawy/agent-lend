package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const (
	DirPerm        os.FileMode = 0o700
	SecretFilePerm os.FileMode = 0o600
)

// WriteFileAtomic writes data to path atomically via a temporary file in the same directory.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, DirPerm); err != nil {
		return fmt.Errorf("create parent dir %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %q: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(perm); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod temp file: %w", err)
		}
	}

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := renameAtomic(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file to %q: %w", path, err)
	}
	cleanup = false

	// Best-effort directory sync on Unix to make the rename durable.
	if runtime.GOOS != "windows" {
		if d, err := os.Open(dir); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}

// renameAtomic retries briefly on Windows where concurrent readers without
// FILE_SHARE_DELETE or antivirus scans can transiently block os.Rename.
func renameAtomic(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	// A busy reader can win many times in a row, so keep trying for a while: a
	// failed save would lose the user's change.
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		time.Sleep(time.Duration(5+rand.IntN(20)) * time.Millisecond)
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
	}
	return err
}

// readFileRetry retries briefly on Windows, where a file cannot be opened while
// another process is replacing it.
func readFileRetry(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	for i := 0; i < 8 && err != nil && runtime.GOOS == "windows" && !errors.Is(err, fs.ErrNotExist); i++ {
		time.Sleep(time.Duration(i+1) * 10 * time.Millisecond)
		data, err = os.ReadFile(path)
	}
	return data, err
}

// WriteSecretFileAtomic writes data atomically with 0600 permissions.
func WriteSecretFileAtomic(path string, data []byte) error {
	return WriteFileAtomic(path, data, SecretFilePerm)
}

// WriteJSONAtomic marshals v as indented JSON and writes it atomically with 0600 permissions.
func WriteJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json for %q: %w", path, err)
	}
	data = append(data, '\n')
	return WriteSecretFileAtomic(path, data)
}

// ReadJSON reads and unmarshals JSON from path into dst.
func ReadJSON(path string, dst any) error {
	data, err := readFileRetry(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("unmarshal json from %q: %w", path, err)
	}
	return nil
}

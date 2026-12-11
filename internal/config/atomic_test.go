package config

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWriteSecretFileAtomic(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "nested", "secret.json")

	first := []byte(`{"token":"one"}`)
	if err := WriteSecretFileAtomic(target, first); err != nil {
		t.Fatalf("WriteSecretFileAtomic(first) error = %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(got, first) {
		t.Errorf("content = %q, want %q", got, first)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("Stat() error = %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("perm = %o, want 0600", perm)
		}
	}

	// Overwrite atomically and verify no leftover temp files.
	second := []byte(`{"token":"two"}`)
	if err := WriteSecretFileAtomic(target, second); err != nil {
		t.Fatalf("WriteSecretFileAtomic(second) error = %v", err)
	}
	got, err = os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile(second) error = %v", err)
	}
	if !bytes.Equal(got, second) {
		t.Errorf("content = %q, want %q", got, second)
	}

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "secret.json" {
		t.Errorf("unexpected leftover files in dir: %v", entries)
	}
}

func TestWriteAndReadJSONAtomic(t *testing.T) {
	t.Parallel()

	type sample struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}

	path := filepath.Join(t.TempDir(), "sample.json")
	in := sample{Name: "alpha", Count: 42}
	if err := WriteJSONAtomic(path, in); err != nil {
		t.Fatalf("WriteJSONAtomic() error = %v", err)
	}

	var out sample
	if err := ReadJSON(path, &out); err != nil {
		t.Fatalf("ReadJSON() error = %v", err)
	}
	if out != in {
		t.Errorf("ReadJSON() = %+v, want %+v", out, in)
	}

	var missing sample
	if err := ReadJSON(filepath.Join(t.TempDir(), "missing.json"), &missing); !os.IsNotExist(err) {
		t.Errorf("ReadJSON(missing) error = %v, want os.ErrNotExist", err)
	}
}

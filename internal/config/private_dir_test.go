package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureDirs_Private(t *testing.T) {
	root := t.TempDir()
	p := Paths{ConfigDir: filepath.Join(root, "cfg"), DataDir: filepath.Join(root, "data")}
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{p.ConfigDir, p.DataDir} {
		if private, err := DirIsPrivate(dir); err != nil || !private {
			t.Errorf("%s private = %v, %v", dir, private, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
			t.Errorf("owner cannot write: %v", err)
		}
	}
}

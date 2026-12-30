package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// openToEveryone makes dir pass access for everyone on to its contents.
func openToEveryone(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("icacls", dir, "/grant", "*S-1-1-0:(OI)(CI)M").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v %s", err, out)
	}
}

func TestEnsureDirs_ClosesInheritedAccess(t *testing.T) {
	root := t.TempDir()
	openToEveryone(t, root)
	own := filepath.Join(root, AppName)
	key := filepath.Join(own, "sub", "key.pem")
	if err := os.MkdirAll(filepath.Dir(key), DirPerm); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if private, err := DirIsPrivate(key); err != nil || private {
		t.Fatalf("setup: key private = %v, %v", private, err)
	}
	if err := (Paths{ConfigDir: own, DataDir: own}).EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{own, filepath.Dir(key), key} {
		if private, err := DirIsPrivate(p); err != nil || !private {
			t.Errorf("%s private = %v, %v", p, private, err)
		}
	}
	if data, err := os.ReadFile(key); err != nil || string(data) != "x" {
		t.Errorf("owner lost access: %q %v", data, err)
	}
}

func TestEnsureDirs_LeavesExistingCustomFolder(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(custom, DirPerm); err != nil {
		t.Fatal(err)
	}
	openToEveryone(t, custom)
	if err := (Paths{ConfigDir: custom, DataDir: custom}).EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	if private, err := DirIsPrivate(custom); err != nil || private {
		t.Errorf("custom folder private = %v, %v, want untouched", private, err)
	}
}

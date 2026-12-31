package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain lets tests rerun this binary as a second process.
func TestMain(m *testing.M) {
	switch path := os.Getenv("AGENT_LEND_TEST_PEERS"); os.Getenv("AGENT_LEND_TEST_ROLE") {
	case "hold": // take the lock and never give it back
		if _, err := LockFile(path, LockWait); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println("locked")
		time.Sleep(time.Minute)
	case "write":
		for i := range 25 {
			err := UpdatePeers(path, func(s *PeerStore) (bool, error) {
				id := fmt.Sprintf("%s-%d", os.Getenv("AGENT_LEND_TEST_ID"), i)
				return true, s.Upsert(Peer{ID: id, Name: id, Role: RoleBorrower})
			})
			if err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
		}
	default:
		os.Exit(m.Run())
	}
}

func helperProcess(t *testing.T, role, path, id string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "AGENT_LEND_TEST_ROLE="+role, "AGENT_LEND_TEST_PEERS="+path, "AGENT_LEND_TEST_ID="+id)
	return cmd
}

func TestUpdatePeers_ProcessesDoNotLoseChanges(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "peers.json")
	errs := make(chan error)
	const procs = 4
	for i := range procs {
		cmd := helperProcess(t, "write", path, fmt.Sprint("proc", i))
		go func() {
			out, err := cmd.CombinedOutput()
			if err != nil {
				err = fmt.Errorf("%w: %s", err, out)
			}
			errs <- err
		}()
	}
	for range procs {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	store, err := LoadPeers(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.Peers) != procs*25 {
		t.Errorf("%d peers saved, want %d", len(store.Peers), procs*25)
	}
}

func TestLockFile_WaitIsBoundedAndCrashReleases(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "peers.json")
	holder := helperProcess(t, "hold", path, "")
	out, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Process.Kill() }()
	buf := make([]byte, 64)
	if n, _ := out.Read(buf); !strings.HasPrefix(string(buf[:n]), "locked") {
		t.Fatalf("holder said %q", buf[:n])
	}

	start := time.Now()
	if _, err := LockFile(path, 50*time.Millisecond); !errors.Is(err, ErrLockTimeout) || !strings.Contains(err.Error(), "peers.json") {
		t.Fatalf("err = %v, want ErrLockTimeout naming the file", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("waited %v", took)
	}

	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	unlock, err := LockFile(path, LockWait)
	if err != nil {
		t.Fatalf("lock after the holder died: %v", err)
	}
	unlock()
}

func TestUpdatePeers_NestedCallsDoNotDeadlock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path, other := filepath.Join(dir, "peers.json"), filepath.Join(dir, "pending_unpair.json")
	add := func(s *PeerStore) (bool, error) {
		return true, s.Upsert(Peer{ID: "p", Name: "p", Role: RoleBorrower})
	}
	err := UpdatePeers(path, func(s *PeerStore) (bool, error) {
		if err := UpdatePeers(other, add); err != nil {
			t.Errorf("nesting another file: %v", err)
		}
		if _, err := LockFile(path, 20*time.Millisecond); !errors.Is(err, ErrLockTimeout) {
			t.Errorf("nesting the same file: %v, want ErrLockTimeout", err)
		}
		return add(s)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUpdatePeers_SavesOnlyChanges(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "peers.json")
	if err := UpdatePeers(path, func(*PeerStore) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an unchanged store was saved: %v", err)
	}
	if err := os.WriteFile(path, []byte("{"), SecretFilePerm); err != nil {
		t.Fatal(err)
	}
	if err := UpdatePeers(path, func(*PeerStore) (bool, error) { return true, nil }); err == nil {
		t.Error("a corrupt peers file was overwritten")
	}
}

// SavePeers overwrites what other processes saved meanwhile, so only tests may
// use it; everything else goes through UpdatePeers.
func TestSavePeers_IsOnlyUsedByTests(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Skip("source tree not available")
	}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			data, err := os.ReadFile(path)
			if strings.Contains(string(data), "config.SavePeers(") {
				t.Errorf("%s calls config.SavePeers; use config.UpdatePeers", path)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

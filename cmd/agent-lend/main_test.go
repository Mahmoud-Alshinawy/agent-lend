package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// The test binary also plays agent-lend itself and a fake Claude CLI, so that
// tests can use real processes, pipes, terminals and signals.
func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "claude" {
		os.Exit(fakeClaude(os.Getenv("AL_TEST_CLAUDE"), os.Getenv("AL_TEST_DIR")))
	}
	if os.Getenv("AL_TEST_AGENT_LEND") == "1" {
		main()
	}
	os.Exit(m.Run())
}

func fakeClaude(mode, dir string) int {
	put := func(name, text string) { _ = os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600) }
	args, _ := json.Marshal(os.Args[1:])
	put("args", string(args))
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	switch mode {
	case "input":
		in, _ := io.ReadAll(os.Stdin)
		put("input", string(in))
	case "finish":
		put("started", "")
		var got []string
		got = append(got, (<-sigs).String())
		for end := time.After(time.Second); ; {
			select {
			case s := <-sigs:
				got = append(got, s.String())
				continue
			case <-end:
			}
			break
		}
		put("finished", strings.Join(got, ","))
	case "stubborn":
		put("started", "")
		time.Sleep(time.Minute)
	case "prompts":
		// One request each time the test asks for it.
		for i := 1; i <= 2; i++ {
			for {
				if _, err := os.Stat(filepath.Join(dir, fmt.Sprint("go", i))); err == nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			req, _ := http.NewRequest(http.MethodPost, os.Getenv("ANTHROPIC_BASE_URL")+"/v1/messages",
				strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":5,"messages":[{"role":"user","content":"ping"}]}`))
			req.Header.Set("Authorization", "Bearer "+os.Getenv("ANTHROPIC_AUTH_TOKEN"))
			req.Header.Set("Anthropic-Version", "2023-06-01")
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				put(fmt.Sprint("reply", i), err.Error())
				return 1
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			put(fmt.Sprint("reply", i), fmt.Sprintf("%d %s", resp.StatusCode, body))
		}
	}
	return 0
}

// processPair is a lender in this process and a paired borrower whose
// agent-lend runs as a process of its own.
type processPair struct {
	lender *harness
	env    []string
	dir    string // what the fake Claude writes
	relay  *relay
}

func newProcessPair(t *testing.T, native platform.Platform) *processPair {
	t.Helper()
	lend, bor := newHarness(t), newHarness(t)
	root := filepath.Dir(bor.paths.ConfigDir)
	bor.paths = config.Paths{ConfigDir: filepath.Join(root, "c", config.AppName), DataDir: filepath.Join(root, "d", config.AppName)}
	d := startNamedLender(t, lend, native, "lender box")
	r := startRelay(t, d.Addr())
	var inv struct {
		InviteToken string `json:"invite_token"`
	}
	lend.apiJSON(t, &inv, "api", "invite")
	var joined map[string]any
	bor.apiJSONInput(t, inv.InviteToken+"\n", &joined, "api", "join", "--invite", "-", "--host", r.addr(), "--alias", "friend")

	p := &processPair{lender: lend, dir: t.TempDir(), relay: r}
	bin := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		b, err := os.ReadFile(self)
		if err == nil {
			err = os.WriteFile(filepath.Join(bin, "claude.exe"), b, 0o700)
		}
		if err != nil {
			t.Fatal(err)
		}
	} else if err := os.Symlink(self, filepath.Join(bin, "claude")); err != nil {
		t.Fatal(err)
	}
	p.env = append(os.Environ(), "AL_TEST_AGENT_LEND=1", "AL_TEST_DIR="+p.dir,
		"HOME="+root, "USERPROFILE="+root,
		"XDG_CONFIG_HOME="+filepath.Join(root, "c"), "XDG_DATA_HOME="+filepath.Join(root, "d"),
		"APPDATA="+filepath.Join(root, "c"), "LOCALAPPDATA="+filepath.Join(root, "d"),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return p
}

func (p *processPair) command(claude string, args ...string) *exec.Cmd {
	self, _ := os.Executable()
	cmd := exec.Command(self, args...)
	cmd.Env = append(p.env[:len(p.env):len(p.env)], "AL_TEST_CLAUDE="+claude)
	return cmd
}

// file waits for something the fake Claude wrote.
func (p *processPair) file(t *testing.T, name string) string {
	t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(p.dir, name)); err == nil && (len(b) > 0 || name == "started") {
			return string(b)
		}
	}
	t.Fatalf("the agent did not write %s", name)
	return ""
}

func (p *processPair) has(name string) bool {
	_, err := os.Stat(filepath.Join(p.dir, name))
	return err == nil
}

//go:build integration && !windows

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const goLenderKey = "fake-go-lender-key"

type openCodeGoUpstream struct {
	t               *testing.T
	start           time.Time
	usageCalls      atomic.Int32
	generationCalls atomic.Int32
}

func (u *openCodeGoUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.Host != "opencode.ai" || r.Header.Get("Authorization") != "Bearer "+goLenderKey {
		return nil, fmt.Errorf("unexpected OpenCode Go upstream destination or credentials: %s %s", r.Method, r.URL)
	}
	response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: r}
	var body string
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/inference/go/v1/usage":
		u.usageCalls.Add(1)
		rolling, weekly := 10, 20
		if u.generationCalls.Load() > 0 {
			rolling, weekly = 13, 25
		}
		response.Header.Set("Content-Type", "application/json")
		body = fmt.Sprintf(`{"usage":{"rolling":{"status":"ok","percent":%d,"resetsAt":%q},"weekly":{"status":"ok","percent":%d,"resetsAt":%q},"monthly":{"status":"ok","percent":30,"resetsAt":%q}}}`,
			rolling, u.start.Add(4*time.Hour).Format(time.RFC3339), weekly, u.start.Add(6*24*time.Hour).Format(time.RFC3339), u.start.Add(25*24*time.Hour).Format(time.RFC3339))
	case r.Method == http.MethodPost && r.URL.Path == "/inference/go/openai/v1/chat/completions":
		u.generationCalls.Add(1)
		defer r.Body.Close()
		var request struct {
			Model         string `json:"model"`
			Stream        bool   `json:"stream"`
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model == "" || !request.Stream || !request.StreamOptions.IncludeUsage {
			u.t.Errorf("OpenCode Go generation request = %+v, decode error = %v", request, err)
		}
		response.Header.Set("Content-Type", "text/event-stream")
		body = `data: {"id":"go-e2e","object":"chat.completion.chunk","created":123,"model":"kimi-k3","choices":[{"delta":{"role":"assistant","content":"Go test answer"},"index":0,"finish_reason":null}]}

data: {"id":"go-e2e","object":"chat.completion.chunk","created":123,"model":"kimi-k3","choices":[{"delta":{},"index":0,"finish_reason":"stop"}]}

data: {"id":"go-e2e","object":"chat.completion.chunk","created":123,"model":"kimi-k3","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16,"opencode":{"billing_source":"go"}}}

data: [DONE]

`
	default:
		return nil, fmt.Errorf("unexpected OpenCode Go upstream route: %s %s", r.Method, r.URL)
	}
	response.Body = io.NopCloser(strings.NewReader(body))
	return response, nil
}

func TestOpenCodeGoNativeCaps(t *testing.T) {
	if _, err := exec.LookPath("opencode"); err != nil {
		t.Skip("OpenCode not installed")
	}
	bin := buildCLI(t)
	for _, tc := range []struct {
		name, flag, cap string
		state           protocol.LeaseState
		refusal         int
	}{
		{"rolling", "--5h", "3", protocol.LeasePaused, http.StatusTooManyRequests},
		{"weekly", "--weekly", "5", protocol.LeaseExpired, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := shortTempDir(t)
			borrowerRoot := filepath.Join(root, "b")
			t.Setenv("HOME", borrowerRoot)
			t.Setenv("USERPROFILE", borrowerRoot)
			w := &world{
				lenderPaths:   sidePaths(filepath.Join(root, "l")),
				borrowerPaths: sidePaths(borrowerRoot),
				plat:          &fakePlatform{base: filepath.Join(root, "eph"), approve: true},
			}
			if err := w.borrowerPaths.EnsureDirs(); err != nil {
				t.Fatal(err)
			}
			fake := filepath.Join(root, "lender-opencode")
			if err := os.WriteFile(fake, []byte(`#!/bin/sh
case "$*" in
  --version) echo 'opencode v2.5.0';;
  'auth export --standalone'|'auth export opencode --standalone') echo '[{"integrationID":"opencode","active":true,"value":{"type":"key","key":"`+goLenderKey+`"}}]';;
  *) exit 1;;
esac
`), 0700); err != nil {
				t.Fatal(err)
			}
			cfg := config.DefaultLenderConfig()
			cfg.ListenAddr = "127.0.0.1:0"
			cfg.DisplayName = "lender-box"
			cfg.OpenCodeBinary = fake
			cfg.OpenCodeGoEnabled = true
			oc := adapters.NewOpenCode()
			oc.Binary = fake
			reg, err := adapters.NewRegistry(oc)
			if err != nil {
				t.Fatal(err)
			}
			up := &openCodeGoUpstream{t: t, start: time.Now().UTC()}
			d, err := daemon.StartDaemon(t.Context(), daemon.DaemonOptions{Paths: w.lenderPaths, Config: &cfg,
				Lender: lender.ServerOptions{Platform: w.plat, Adapters: reg, ProxyTransport: up},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Stop() })
			w.daemon = d
			peer := w.join(t)
			borrowerSide := cli{bin: bin, root: borrowerRoot}
			stdout, stderr, code := borrowerSide.run(t, "", "use", "--source", "subscription", "--peer-id", peer.ID,
				"--project", t.TempDir(), "--no-bar", tc.flag, tc.cap, "opencode", "--", "run", "--model", "opencode-go/glm-5.4", "--format", "json", "--title", "OpenCode Go test", "Say hello")
			if code != 0 || !strings.Contains(stdout, "Go test answer") || strings.Contains(stdout+stderr, goLenderKey) {
				t.Fatalf("native OpenCode Go exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			leases, err := borrower.NewLeaseBook(w.borrowerPaths.DataDir).List()
			if err != nil || len(leases) != 1 {
				t.Fatalf("borrowed leases = %+v, error = %v", leases, err)
			}
			lease := leases[0]
			if lease.Agent != "opencode" || lease.Model != "" || lease.Provider != "opencode-go" || lease.Balance != (protocol.Balance{}) {
				t.Fatalf("unexpected OpenCode Go launch lease: %+v", lease)
			}

			conn, err := borrower.Connect(t.Context(), peer, borrower.DialOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var status protocol.LeaseStatus
			waitFor(t, "OpenCode Go postflight accounting and cap", stepTimeout, func() bool {
				status, err = conn.LeaseStatus(t.Context(), lease.LeaseID)
				return err == nil && status.State == tc.state
			})
			if status.Agent != "opencode-go" || status.Provider != "opencode-go" || status.UsedFiveHourPct != 3 || status.UsedWeeklyPct != 5 || status.Balance != (protocol.Balance{}) || status.UsedUSD != 0 {
				t.Fatalf("unexpected OpenCode Go lender accounting: %+v", status)
			}
			if n := up.usageCalls.Load(); n < 3 {
				t.Fatalf("OpenCode Go usage checks = %d, want lease, preflight and postflight checks", n)
			}
			assertOpenCodeGoRefusal(t, conn, lease.LeaseID, tc.refusal)
			if n := up.generationCalls.Load(); n != 1 {
				t.Fatalf("OpenCode Go upstream generations = %d, want 1 after cap refusal", n)
			}
		})
	}
}

func assertOpenCodeGoRefusal(t *testing.T, conn *borrower.Conn, leaseID string, want int) {
	t.Helper()
	px := leaseProxy(t, conn, leaseID, proxypolicy.WireOpenAI)
	defer px.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, px.URL()+"/chat/completions", strings.NewReader(`{"model":"kimi-k3","messages":[{"role":"user","content":"second generation"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+px.Secret())
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{Timeout: stepTimeout}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want || !strings.Contains(string(body), "agent-lend") {
		t.Fatalf("generation after cap: HTTP %d, want %d, body %s, error %v", resp.StatusCode, want, body, err)
	}
}

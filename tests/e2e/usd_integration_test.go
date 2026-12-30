//go:build integration && !windows

package e2e

import (
	"context"
	"encoding/json"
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

type mockDeepSeek struct {
	calls atomic.Int64
	t     *testing.T
}

func (m *mockDeepSeek) RoundTrip(r *http.Request) (*http.Response, error) {
	m.calls.Add(1)
	var req struct {
		Max   int64 `json:"max_tokens"`
		Model string
	}
	if r.URL.Host != "api.deepseek.com" || r.Header.Get("Authorization") != "Bearer fake-lender" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Max <= 0 || req.Model != "deepseek-flash" {
		m.t.Error("incorrect request bounds or auth")
	}
	sse := `data: {"id":"test","object":"chat.completion.chunk","created":123,"model":"deepseek-flash","choices":[{"delta":{"role":"assistant","content":"mock result"},"index":0,"finish_reason":null}]}

data: {"id":"test","object":"chat.completion.chunk","created":123,"model":"deepseek-flash","choices":[{"delta":{},"index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":500,"completion_tokens":100,"prompt_cache_hit_tokens":200,"prompt_cache_miss_tokens":300}}

data: [DONE]

`
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
}

func TestNativeOpenCodeUSD(t *testing.T) {
	if _, err := exec.LookPath("opencode"); err != nil {
		t.Skip("OpenCode not installed")
	}
	root := shortTempDir(t)
	bin := filepath.Join(root, "fake-lender-opencode")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
case "$1" in
 --version) echo 'opencode v2.5.0';;
 auth) echo '[{"integrationID":"deepseek","active":true,"value":{"type":"key","key":"fake-lender"}}]';;
 *) exit 1;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-box"
	cfg.OpenCodeBinary = bin
	cfg.AllowedOpenCodeProviders = []string{"deepseek"}
	oc := adapters.NewOpenCode()
	oc.Binary = bin
	reg, err := adapters.NewRegistry(oc)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{lenderPaths: sidePaths(filepath.Join(root, "l")), borrowerPaths: sidePaths(filepath.Join(root, "b")), plat: &fakePlatform{base: filepath.Join(root, "eph"), approve: true}}
	if err := w.borrowerPaths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	up := &mockDeepSeek{t: t}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	d, err := daemon.StartDaemon(ctx, daemon.DaemonOptions{Paths: w.lenderPaths, Config: &cfg, Lender: lender.DaemonOptions{Platform: w.plat, Adapters: reg, ProxyTransport: up}})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()
	w.daemon = d
	peer := w.join(t)
	conn, err := borrower.Connect(ctx, peer, borrower.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	a, err := conn.RequestLease(ctx, protocol.LeaseRequest{Agent: "opencode", Provider: "deepseek", Mode: "proxy", USDVersion: protocol.USDVersion, MaxUSD: 1, Budget: proxypolicy.Dollar})
	if err != nil {
		t.Fatal(err)
	}
	board := borrower.NewStatusBoard("lender", "opencode")
	px, err := borrower.StartLocalProxy(borrower.LocalProxyOptions{Conn: conn, LeaseID: a.LeaseID, Wire: proxypolicy.WireOpenAI, Board: board})
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	home := t.TempDir()
	spec, err := borrower.BuildLaunch(borrower.LaunchParams{Agent: "opencode", Provider: "deepseek", Model: a.Model, ProxyURL: px.URL(), Secret: px.Secret(), AgentArgs: []string{"run", "--format", "json", "--title", "OpenCode USD test", "say hello"}, BaseEnv: []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1", "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_PROJECT_CONFIG=1"}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = home
	cmd.Env = spec.Env
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "mock result") || strings.Contains(string(out)+strings.Join(spec.Env, " "), "fake-lender") {
		t.Fatalf("native launch: %v %s", err, out)
	}
	for {
		env := awaitEvent(t, conn, protocol.MsgLeaseUsage, a.LeaseID)
		st, err := protocol.DecodePayload[protocol.LeaseStatus](env)
		if err != nil {
			t.Fatal(err)
		}
		board.ApplyLeaseStatus(st)
		if st.Balance.Reserved == 0 && st.Balance.Spent() > 0 {
			break
		}
	}
	b := board.Get().Balance
	n := up.calls.Load()
	if n < 1 || b.Uncertain != 0 || (b.Spent() != proxypolicy.USD(n)*211200000 && b.Spent() != proxypolicy.USD(n)*105600000) {
		t.Fatalf("%d requests, %+v", n, b)
	}
	t.Logf("native calls %d, billed %d picoUSD", n, b.Spent())
}

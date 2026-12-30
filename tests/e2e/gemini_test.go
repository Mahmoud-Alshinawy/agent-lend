package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const fakeGeminiKey = "fake-gemini-lender-000000001"

type geminiTransport struct {
	t    *testing.T
	mu   sync.Mutex
	hits int
}

func (g *geminiTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	g.hits++
	g.mu.Unlock()
	if r.URL.Scheme != "https" || r.URL.Host != "generativelanguage.googleapis.com" || r.URL.RawQuery != "alt=sse" || r.Header.Get("X-Goog-Api-Key") != fakeGeminiKey || len(r.Header) != 2 {
		g.t.Error("upstream routing or header isolation failed")
	}
	b, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(b), `"candidateCount":1`) {
		g.t.Error("unnormalized request")
	}
	if strings.Contains(string(b), "small-balance") && !strings.Contains(string(b), `"maxOutputTokens":25237}`) {
		g.t.Error("did not enforce the affordable output limit on the wire")
	}
	if strings.Contains(string(b), "mid-generation") {
		reader, writer := io.Pipe()
		go func() {
			defer writer.Close()
			_, _ = io.WriteString(writer, "data: {\"candidates\":[]}\n\n")
			<-r.Context().Done()
		}()
		return &http.Response{StatusCode: 200, Body: reader, Header: http.Header{}}, nil
	}
	if strings.Contains(string(b), "error-leak") {
		return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(fakeGeminiKey)), Header: http.Header{"X-Project-Id": {fakeGeminiKey}}}, nil
	}
	if strings.Contains(string(b), "simulate-interruption") {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {")), Header: http.Header{}}, nil
	}
	sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"PONG"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12000,"cachedContentTokenCount":4000,"candidatesTokenCount":250,"thoughtsTokenCount":150,"totalTokenCount":12400}}` + "\n\n"
	if strings.Contains(string(b), "first-debit") {
		sse = `data: {"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":558202,"candidatesTokenCount":1,"totalTokenCount":558203}}` + "\n\n"
	}
	if strings.Contains(string(b), "final-debit") {
		sse = `data: {"candidates":[{"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":1048576,"candidatesTokenCount":65536,"totalTokenCount":1114112}}` + "\n\n"
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"X-Project-Id": {fakeGeminiKey}}, Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
}

func geminiWorld(t *testing.T) (*world, *geminiTransport, config.Peer) {
	root := shortTempDir(t)
	w := &world{lenderPaths: sidePaths(filepath.Join(root, "l")), borrowerPaths: sidePaths(filepath.Join(root, "b")), plat: &fakePlatform{base: filepath.Join(root, "eph"), approve: true}, runner: &mockRunner{}, approver: &fakeApprover{}}
	if err := w.borrowerPaths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	if err := w.lenderPaths.SaveGeminiKey([]byte(fakeGeminiKey)); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-box"
	cfg.AutoApproveTrusted = true
	cfg.AllowExperimentalAgents = false
	cfg.AllowedModels = []string{proxypolicy.GeminiLite, proxypolicy.GeminiFlash}
	up := &geminiTransport{t: t}
	d, err := daemon.StartDaemon(context.Background(), daemon.DaemonOptions{Paths: w.lenderPaths, Config: &cfg, Lender: lender.DaemonOptions{Platform: w.plat, Adapters: noAdapters, ProxyTransport: up, LauncherOpts: []lender.LauncherOption{lender.WithProcessRunner(w.runner)}}})
	if err != nil {
		t.Fatal(err)
	}
	w.daemon = d
	t.Cleanup(func() { _ = d.Stop() })
	return w, up, w.join(t)
}

func geminiBorrow(t *testing.T, peer config.Peer, budget proxypolicy.USD) (*borrower.Conn, string, *borrower.LocalProxy) {
	ctx := context.Background()
	conn, err := borrower.Connect(ctx, peer, borrower.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	agents, err := conn.LendableAgents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range agents {
		if a.Name == "agy" && a.Available && !a.Experimental && strings.Join(a.Modes, ",") == "proxy" && a.USDVersion == protocol.USDVersion {
			found = true
		}
	}
	if !found {
		t.Fatalf("key-only lender: %+v", agents)
	}
	req := protocol.LeaseRequest{Agent: "agy", Mode: protocol.ModeProxy, Provider: "gemini", MaxHours: 3, Budget: budget, MaxUSD: budget.Float64(), USDVersion: protocol.USDVersion, RequestedModel: proxypolicy.GeminiLite}
	appr, err := conn.RequestLease(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	px, err := borrower.StartLocalProxy(borrower.LocalProxyOptions{Conn: conn, LeaseID: appr.LeaseID, Wire: proxypolicy.WireGemini, Board: borrower.NewStatusBoard("lender", "agy")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = px.Close() })
	return conn, appr.LeaseID, px
}

func TestGeminiBorrow(t *testing.T) {
	// Cover Flash's higher reservation during the December transition as well.
	for _, budget := range []proxypolicy.USD{50 * proxypolicy.Cent, proxypolicy.Dollar, 250 * proxypolicy.Cent} {
		t.Run(budget.String(), func(t *testing.T) {
			w, up, peer := geminiWorld(t)
			c, id, px := geminiBorrow(t, peer, budget)
			if msg := w.plat.lastRequest().Body; !strings.Contains(msg, "Gemini Developer API") || !strings.Contains(msg, budget.String()) || strings.Contains(msg, "5h") {
				t.Fatal("manual financial approval missing", msg)
			}
			post := func(model, prompt string, want int) {
				req, _ := http.NewRequest("POST", px.URL()+proxypolicy.GeminiPath(model)+"?alt=sse", strings.NewReader(fmt.Sprintf(`{"contents":[{"parts":[{"text":%q}]}]}`, prompt)))
				req.Header.Set("X-Goog-Api-Key", px.Secret())
				for _, h := range []string{"Authorization", "Cookie", "X-Goog-User-Project", "X-Goog-Request-Params", "X-Goog-Quota-User"} {
					req.Header.Set(h, "borrower")
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				defer resp.Body.Close()
				out, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != want || strings.Contains(string(out), fakeGeminiKey) || resp.Header.Get("X-Project-Id") != "" {
					t.Errorf("%s got %d want %d: %s", model, resp.StatusCode, want, out)
				}
			}
			post(proxypolicy.GeminiPro, "restricted", 403)
			post("unpriced", "unsupported", 403)
			var wg sync.WaitGroup
			for _, s := range []string{"title", "local tool", "follow-up"} {
				wg.Add(1)
				go func() { defer wg.Done(); post(proxypolicy.GeminiLite, s, 200) }()
			}
			wg.Wait()
			want := proxypolicy.USD(3 * 2700000000)
			expected := 3
			if budget >= 2*proxypolicy.Dollar || budget == proxypolicy.Dollar && time.Now().Before(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)) {
				post(proxypolicy.GeminiFlash, "switched", 200)
				expected++
				flashCost := proxypolicy.USD(7800000000)
				if !time.Now().Before(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
					flashCost *= 2
				}
				want += flashCost
			} else {
				post(proxypolicy.GeminiFlash, "too expensive", 402)
			}
			post(proxypolicy.GeminiLite, "simulate-interruption", 200)
			expected++
			ctx := context.Background()
			deadline := time.Now().Add(3 * time.Second)
			for {
				st, err := c.LeaseStatus(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if st.Balance.Reserved == 0 && st.Balance.Uncertain != 0 {
					if st.Balance.Calculated != want || st.Balance.Uncertain != 360448000000 || st.FiveHourUtilization != 0 || st.ReservePct != 0 {
						t.Fatalf("balance=%+v", st.Balance)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal(st.Balance)
				}
				time.Sleep(time.Millisecond)
			}
			if budget == 50*proxypolicy.Cent {
				for range 3 {
					post(proxypolicy.GeminiLite, "retry", 402)
				}
			}
			up.mu.Lock()
			defer up.mu.Unlock()
			if up.hits != expected {
				t.Fatalf("%d upstream requests, want %d", up.hits, expected)
			}
		})
	}
}

func geminiPost(t *testing.T, px *borrower.LocalProxy, prompt string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), "POST", px.URL()+proxypolicy.GeminiPath(proxypolicy.GeminiLite)+"?alt=sse", strings.NewReader(fmt.Sprintf(`{"contents":[{"parts":[{"text":%q}]}]}`, prompt)))
	req.Header.Set("X-Goog-Api-Key", px.Secret())
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestGeminiRevokeStreaming(t *testing.T) {
	w, _, peer := geminiWorld(t)
	_, id, px := geminiBorrow(t, peer, proxypolicy.Dollar)
	r := geminiPost(t, px, "mid-generation")
	defer r.Body.Close()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(r.Body, buf); err != nil || string(buf) != "data:" {
		t.Fatal("no incremental event", err)
	}
	if _, err := w.daemon.RevokeLease(id, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r.Body); err != nil && strings.Contains(err.Error(), "timeout") {
		t.Fatal("stream not closed")
	}
}

func TestGeminiExhaustionAndRedaction(t *testing.T) {
	_, up, peer := geminiWorld(t)
	c, id, px := geminiBorrow(t, peer, 50*proxypolicy.Cent)
	for _, text := range []string{"first-debit", "final-debit", "retry", "retry"} {
		resp := geminiPost(t, px, text)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if (text == "retry") != (resp.StatusCode >= 400) {
			t.Fatal(text, resp.StatusCode)
		}
	}
	st, err := c.LeaseStatus(t.Context(), id)
	if err != nil || !st.Balance.Exhausted() || st.Balance.Spent() != 50*proxypolicy.Cent {
		t.Fatal(st.Balance, err)
	}
	up.mu.Lock()
	hits := up.hits
	up.mu.Unlock()
	if hits != 2 {
		t.Fatal(hits)
	}
	_, _, px2 := geminiBorrow(t, peer, proxypolicy.Dollar)
	resp := geminiPost(t, px2, "error-leak")
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 502 || strings.Contains(string(data), fakeGeminiKey) || resp.Header.Get("X-Project-Id") != "" {
		t.Fatal("upstream diagnostics leaked")
	}
}

func TestGeminiSmallBalance(t *testing.T) {
	_, _, peer := geminiWorld(t)
	_, _, px := geminiBorrow(t, peer, 30*proxypolicy.Cent)
	resp := geminiPost(t, px, "small-balance")
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
}

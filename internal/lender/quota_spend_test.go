package lender

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

type fixedPlan proxypolicy.USD

func (f fixedPlan) Bound(available proxypolicy.USD) (proxypolicy.USDBound, error) {
	return proxypolicy.USDBound{Body: []byte("{}"), MaxCharge: proxypolicy.USD(f)}, nil
}

func testUSDLease(id, agent, provider, mode string, amount proxypolicy.USD) LeaseCreateParams {
	return LeaseCreateParams{ID: id, PeerID: "friend", Agent: agent, Provider: provider, Mode: mode, MaxUSD: amount.Float64(), Budget: amount}
}

func TestUSDAtomicRestartAndGemini(t *testing.T) {
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	engine := func() *QuotaEngine {
		q, err := NewQuotaEngine(store, 20)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := engine()
	params := testUSDLease("a", "agy", "synthetic-gemini", protocol.ModeProxy, proxypolicy.Dollar)
	if _, err := q.CreateLease(params); err != nil {
		t.Fatal(err)
	}
	params.Budget *= 2
	params.MaxUSD = 2
	if _, err := q.CreateLease(params); err == nil {
		t.Fatal("increased authorized limit")
	}
	var wg sync.WaitGroup
	ch := make(chan usdHold, 20)
	for range 20 {
		wg.Go(func() {
			if h, _, err := q.reserveUSD("a", fixedPlan(50*proxypolicy.Cent)); err == nil {
				ch <- h
			}
		})
	}
	wg.Wait()
	if len(ch) != 2 {
		t.Fatalf("%d admissions", len(ch))
	}
	h := <-ch
	if err := q.settleUSD("a", h, &proxypolicy.USDUsage{Charge: 123456, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	if err := q.settleUSD("a", h, nil); err == nil {
		t.Fatal("double settlement")
	}
	q = engine()
	r, _ := q.GetLease("a")
	if r.Balance.Uncertain != 50*proxypolicy.Cent || r.Balance.Reserved != 0 || r.Balance.Available() != 50*proxypolicy.Cent-123456 {
		t.Fatal(r)
	}
	if _, _, err := q.reserveUSD("a", fixedPlan(50*proxypolicy.Cent)); err == nil {
		t.Fatal("restart replenished funds")
	}
	h, _, err := q.reserveUSD("a", fixedPlan(r.Balance.Available()))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.settleUSD("a", h, nil); err != nil {
		t.Fatal(err)
	}
	r, _ = engine().GetLease("a")
	if r.Balance.Available() != 0 || r.Balance.Uncertain != proxypolicy.Dollar-123456 {
		t.Fatal(r)
	}
}

func TestUSDStoreFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leases.json")
	q, _ := NewQuotaEngine(NewLeaseStore(path), 20)
	if _, err := q.CreateLease(testUSDLease("a", "opencode", "deepseek", "proxy", proxypolicy.Dollar)); err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	os.Mkdir(path, 0700)
	if _, _, err := q.reserveUSD("a", fixedPlan(1)); err == nil {
		t.Fatal("admitted despite persistence failure")
	}
}

func newUSDHarness(t *testing.T, mode string, budget proxypolicy.USD) *proxyHarness {
	h := newProxyHarness(t, func(cfg *config.LenderConfig) { cfg.AllowedOpenCodeProviders = []string{"deepseek"} })
	p := testUSDLease("usd", "opencode", "deepseek", mode, budget)
	p.PeerID = h.peerID
	if _, err := h.d.quota.CreateLease(p); err != nil {
		t.Fatal(err)
	}
	h.leaseID = p.ID
	h.d.proxy.creds.run = func(context.Context, refreshCmd) ([]byte, error) {
		return []byte(`[{"integrationID":"deepseek","value":{"type":"key","key":"` + lenderToken + `"}}]`), nil
	}
	h.up.handle = func(r *http.Request, body []byte) *http.Response {
		if r.Header.Get("Authorization") != "Bearer "+lenderToken || r.Header.Get("Anthropic-Beta") != "" || r.URL.Host != "api.deepseek.com" {
			t.Error("incorrect credentials/target")
		}
		return respond(200, nil, strings.NewReader(`{"echo":"`+lenderToken+`","usage":{"prompt_tokens":500,"prompt_cache_hit_tokens":200,"prompt_cache_miss_tokens":300,"completion_tokens":100}}`))
	}
	return h
}

func (h *proxyHarness) settled(t *testing.T) protocol.Balance {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		r, _ := h.d.quota.GetLease(h.leaseID)
		if r.Balance.Reserved == 0 {
			return r.Balance
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("did not settle")
	return protocol.Balance{}
}

func TestUSDProxyAndReconnect(t *testing.T) {
	for _, amount := range []proxypolicy.USD{50 * proxypolicy.Cent, proxypolicy.Dollar} {
		h := newUSDHarness(t, "proxy", amount)
		for i := 1; i <= 3; i++ {
			resp, body := h.do("POST", "/chat/completions", borrowerHeaders, borrowerBody("deepseek-flash"))
			if resp.StatusCode != 200 || strings.Contains(body, lenderToken) {
				t.Fatalf("unsafe response %d %s", resp.StatusCode, body)
			}
			b := h.settled(t)
			want := proxypolicy.USD(i) * 211200000
			if b.Calculated != want && b.Calculated != want/2 {
				t.Fatalf("%+v", b)
			}
			h.conn = h.connect()
		}
		if h.up.n() != 3 {
			t.Fatal(h.up.n())
		}
		resp, _ := h.do("POST", "/chat/completions", nil, borrowerBody("deepseek-v4-pro"))
		if resp.StatusCode != 402 || h.up.n() != 3 {
			t.Fatal("expensive model admitted")
		}
		resp, _ = h.do("POST", "/chat/completions", nil, borrowerBody("unknown"))
		if resp.StatusCode != 400 || h.up.n() != 3 {
			t.Fatal("unknown model admitted")
		}
	}
}

func TestUSDNoDispatchAfterExhaustion(t *testing.T) {
	h := newUSDHarness(t, "proxy", proxypolicy.Dollar)
	q := h.d.quota
	hold, _, err := q.reserveUSD(h.leaseID, fixedPlan(proxypolicy.Dollar))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.settleUSD(h.leaseID, hold, &proxypolicy.USDUsage{Charge: proxypolicy.Dollar}); err != nil {
		t.Fatal(err)
	}
	resp, body := h.do("POST", "/chat/completions", nil, borrowerBody("deepseek-flash"))
	if resp.StatusCode != 402 || !strings.Contains(body, "Borrowing budget exhausted ($1.00 / $1.00)") || h.up.n() != 0 {
		t.Fatal(body)
	}
}

func TestUSDInterruptedAndRetry(t *testing.T) {
	for _, tc := range []struct {
		code       int
		kind, body string
	}{{200, "text/event-stream", "data: {\"choices\":[]}\n\n"}, {200, "application/json", "{}"}, {502, "application/json", "{}"}} {
		h := newUSDHarness(t, "proxy", 50*proxypolicy.Cent)
		h.up.handle = func(*http.Request, []byte) *http.Response {
			return respond(tc.code, map[string]string{"Content-Type": tc.kind}, strings.NewReader(tc.body))
		}
		h.do("POST", "/chat/completions", nil, borrowerBody("deepseek-flash"))
		if b := h.settled(t); b.Uncertain == 0 || b.Spent() != 0 {
			t.Fatal(b)
		}
		resp, _ := h.do("POST", "/chat/completions", nil, borrowerBody("deepseek-flash"))
		if resp.StatusCode != 402 || h.up.n() != 1 {
			t.Fatal("unsafe retry")
		}
	}
}

func TestChatUSDGate(t *testing.T) {
	h := newUSDHarness(t, "chat", 50*proxypolicy.Cent)
	rec, _ := h.d.quota.GetLease(h.leaseID)
	ln, key, err := h.d.proxy.chatListener(rec)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for _, auth := range []string{"invalid", key} {
		req, _ := http.NewRequest("POST", "http://"+ln.Addr().String()+"/chat/completions", strings.NewReader(borrowerBody("deepseek-flash")))
		req.Header.Set("Authorization", "Bearer "+auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if (resp.StatusCode == 200) != (auth == key) {
			t.Fatal(resp.StatusCode)
		}
	}
	if h.up.n() != 1 || h.settled(t).Calculated == 0 {
		t.Fatal("chat bypassed financial gate")
	}
}

func TestFinancialApprovalPolicy(t *testing.T) {
	for _, global := range []bool{true, false} {
		h := newChatHarness(t, harnessOpts{noLease: true, cfg: func(c *config.LenderConfig) {
			c.AutoApproveTrusted = global
		}})
		det := installed("opencode")
		det.KeyProviders = []string{"deepseek"}
		reg, err := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewOpenCode(), res: det})
		if err != nil {
			t.Fatal(err)
		}
		h.d.adapters = reg
		peers, _ := config.LoadPeers(h.paths.PeersPath())
		peer, _ := peers.GetByID(h.peerID)
		peer.AutoApprove = &config.AutoApprovePolicy{Enabled: true, MaxUSD: 10}
		peers.Upsert(peer)
		config.SavePeers(h.paths.PeersPath(), peers)
		r := protocol.LeaseRequest{Agent: "opencode", Provider: "deepseek", Mode: "proxy", MaxUSD: 5, Budget: 5 * proxypolicy.Dollar, USDVersion: 1, MaxHours: 3}
		for _, change := range []func(*protocol.LeaseRequest){func(q *protocol.LeaseRequest) { q.Budget = 0 }, func(q *protocol.LeaseRequest) { q.USDVersion = 0 }, func(q *protocol.LeaseRequest) { q.MaxTokens = 1 }, func(q *protocol.LeaseRequest) { q.MaxUSD = 7 }, func(q *protocol.LeaseRequest) { q.AllowRollover = true }} {
			bad := r
			change(&bad)
			if a := h.conn.requestLease(bad); a.Approved {
				t.Fatal("malformed lease approved")
			}
		}
		h.plat.mu.Lock()
		h.plat.outcome = platform.Denied
		h.plat.mu.Unlock()
		for i := range 3 {
			r.RequestID = fmt.Sprint(i)
			if a := h.conn.requestLease(r); a.Approved {
				t.Fatal("automatic financial approval")
			}
		}
		h.plat.mu.Lock()
		body := h.plat.lastReq.Body
		h.plat.outcome = platform.ApprovedOnce
		h.plat.mu.Unlock()
		if !strings.Contains(body, "$5.00") || !strings.Contains(body, "DeepSeek") || !strings.Contains(body, "paid API credits") || strings.Contains(body, "Reserve") {
			t.Fatal(body)
		}
		for i := range 2 {
			if err := h.conn.ctrl.WriteMessage(protocol.MsgLeaseRequest, fmt.Sprint(i), r); err != nil {
				t.Fatal(err)
			}
		}
		ids := map[string]bool{}
		for range 2 {
			a, _ := protocol.DecodePayload[protocol.LeaseApproval](h.conn.next(protocol.MsgLeaseApproval))
			if !a.Approved || a.Budget != r.Budget || ids[a.LeaseID] {
				t.Fatal(a)
			}
			ids[a.LeaseID] = true
		}
	}
}

func TestUSDModelSwitch(t *testing.T) {
	h := newUSDHarness(t, "proxy", 5*proxypolicy.Dollar)
	var spent proxypolicy.USD
	for _, tc := range []struct {
		model string
		peak  proxypolicy.USD
	}{{"deepseek-flash", 211200000}, {"deepseek-v4-pro", 800800000}} {
		resp, body := h.do("POST", "/chat/completions", nil, borrowerBody(tc.model))
		if resp.StatusCode != 200 {
			t.Fatal(body)
		}
		b := h.settled(t)
		if delta := b.Calculated - spent; delta != tc.peak && delta != tc.peak/2 {
			t.Fatalf("%s charged %d picoUSD", tc.model, delta)
		}
		spent = b.Calculated
	}
}

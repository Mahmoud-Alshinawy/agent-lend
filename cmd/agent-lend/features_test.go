package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/service"
)

type fakeRawTerm struct {
	chunks [][]byte
	out    bytes.Buffer
}

func (f *fakeRawTerm) Read(p []byte) (int, error) {
	if len(f.chunks) == 0 {
		return 0, io.EOF
	}
	c := f.chunks[0]
	f.chunks = f.chunks[1:]
	n := copy(p, c)
	return n, nil
}
func (f *fakeRawTerm) Write(p []byte) (int, error)         { return f.out.Write(p) }
func (f *fakeRawTerm) IsTerminal() bool                    { return true }
func (f *fakeRawTerm) Size() (uint16, uint16)              { return 100, 30 }
func (f *fakeRawTerm) MakeRaw() (func() error, error)      { return func() error { return nil }, nil }
func (f *fakeRawTerm) Resizes(context.Context) <-chan struct{} { return nil }
func (f *fakeRawTerm) Env(string) string                   { return "" }

func TestPickRaw_ArrowKeysAndEscape(t *testing.T) {
	t.Parallel()

	t.Run("down down enter selects third option", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
		term := &fakeRawTerm{chunks: [][]byte{
			[]byte("\x1b[B"), // down -> 1
			[]byte("\x1b[B"), // down -> 2
			[]byte("\r"),     // enter
		}}
		idx, err := a.pickRaw(term, "Active sessions:", []string{"one", "two", "three"}, 0)
		if err != nil || idx != 2 {
			t.Fatalf("pickRaw = (%d, %v), want (2, nil)", idx, err)
		}
	})

	t.Run("up wraps to last option", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
		term := &fakeRawTerm{chunks: [][]byte{
			[]byte("\x1b[A"), // up wraps 0 -> 2
			[]byte("\r"),
		}}
		idx, err := a.pickRaw(term, "Sessions:", []string{"one", "two", "three"}, 0)
		if err != nil || idx != 2 {
			t.Fatalf("pickRaw = (%d, %v), want (2, nil)", idx, err)
		}
	})

	t.Run("digit shortcut selects directly", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
		term := &fakeRawTerm{chunks: [][]byte{[]byte("2")}}
		idx, err := a.pickRaw(term, "Sessions:", []string{"one", "two"}, 0)
		if err != nil || idx != 1 {
			t.Fatalf("pickRaw = (%d, %v), want (1, nil)", idx, err)
		}
	})

	t.Run("escape cancels", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
		term := &fakeRawTerm{chunks: [][]byte{[]byte{0x1b}}}
		if _, err := a.pickRaw(term, "Sessions:", []string{"one", "two"}, 0); !errors.Is(err, errPickCancelled) {
			t.Fatalf("err = %v, want errPickCancelled", err)
		}
	})

	t.Run("destructive picker defaults cursor to Cancel and digits only move cursor", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
		// Immediate Enter on destructive picker cancels instead of deleting item 1.
		term := &fakeRawTerm{chunks: [][]byte{[]byte("\r")}}
		if _, err := a.pickRaw(term, "Stop:", []string{"lease-1", "lease-2"}, -1); !errors.Is(err, errPickCancelled) {
			t.Fatalf("immediate Enter on destructive picker err = %v, want errPickCancelled", err)
		}

		// Digit '2' moves cursor to item 2 without executing until Enter.
		out.Reset()
		errBuf.Reset()
		term2 := &fakeRawTerm{chunks: [][]byte{[]byte("2"), []byte("\r")}}
		idx, err := a.pickRaw(term2, "Stop:", []string{"lease-1", "lease-2"}, -1)
		if err != nil || idx != 1 {
			t.Fatalf("destructive digit+Enter = (%d, %v), want (1, nil)", idx, err)
		}
	})
}

func TestAutoApprovePolicy_Allows(t *testing.T) {
	t.Parallel()

	p := &config.AutoApprovePolicy{
		Enabled:        true,
		MaxHours:       2,
		MaxFiveHourPct: 10,
	}
	if !p.Allows("claude", false, false, 90*time.Minute, 10, 0, 0, 0) {
		t.Error("expected within-limit claude request to be allowed")
	}
	if p.Allows("claude", false, true, 90*time.Minute, 10, 0, 0, 0) {
		t.Error("allow-rollover must never auto-approve")
	}
	if p.Allows("claude", false, false, 3*time.Hour, 10, 0, 0, 0) {
		t.Error("exceeding max hours must not auto-approve")
	}
	if p.Allows("claude", false, false, time.Hour, 0, 0, 0, 0) {
		t.Error("uncapped 5h request must not auto-approve when MaxFiveHourPct > 0")
	}
	if p.Allows("claude", false, false, time.Hour, 20, 0, 0, 0) {
		t.Error("exceeding 5h cap must not auto-approve")
	}
	if p.Allows("agy", true, false, time.Hour, 10, 0, 0, 0) {
		t.Error("experimental agent must not auto-approve unless explicitly listed")
	}
	p.AllowedAgents = []string{"agy"}
	if !p.Allows("agy", true, false, time.Hour, 10, 0, 0, 0) {
		t.Error("explicitly allowed experimental agent should auto-approve")
	}
}

func TestInviteToken_RoundTrip(t *testing.T) {
	t.Parallel()

	tok := encodeInviteToken(&service.PairInfo{
		Code:      "SECRET-1234",
		Name:      "my desktop",
		LAN:       "192.168.1.5:7433",
		Tailscale: "100.64.0.1:7433",
		SPKIPin:   "sha256:abcdef",
	})
	if !isInviteToken(tok) {
		t.Fatalf("unexpected token: %q", tok)
	}
	if strings.Contains(tok, "SECRET") {
		t.Fatal("invite token must never embed the pairing code")
	}
	got, err := decodeInviteToken(tok)
	if err != nil {
		t.Fatalf("decodeInviteToken: %v", err)
	}
	if got.Name != "my desktop" || got.LAN != "192.168.1.5:7433" || got.Tailscale != "100.64.0.1:7433" || got.Pin != "sha256:abcdef" {
		t.Fatalf("decoded = %+v", got)
	}
	// Pasting the whole `agent-lend join alend1:...` line also decodes cleanly.
	got2, err := decodeInviteToken("  agent-lend join " + tok + "\n")
	if err != nil || got2.Pin != got.Pin || got2.LAN != got.LAN {
		t.Fatalf("decodeInviteToken pasted command = (%+v, %v)", got2, err)
	}
}

func TestPeers_ListTrustUntrustAndRemove(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-box"
	if err := config.SaveLenderConfig(h.paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	peers := &config.PeerStore{
		Peers: []config.Peer{
			{ID: "b1", Name: "fedora-pc", Role: config.RoleBorrower, AddedAt: now},
			{ID: "l1", Name: "alice", Role: config.RoleLender, Endpoints: config.PeerEndpoints{LAN: "127.0.0.1:7433"}, Token: "tok", AddedAt: now},
		},
	}
	if err := config.SavePeers(h.paths.PeersPath(), peers); err != nil {
		t.Fatal(err)
	}

	// List shows both borrower and lender.
	if code := h.run(t, "", "peers"); code != exitOK {
		t.Fatalf("peers list exit = %d: %s", code, h.stderr.String())
	}
	if !strings.Contains(h.stdout.String(), "fedora-pc") || !strings.Contains(h.stdout.String(), "alice") {
		t.Fatalf("peers list output:\n%s", h.stdout.String())
	}

	// Trust fedora-pc via interactive preset #1 (<=2h, 5h<=10%).
	if code := h.run(t, "1\n", "peers", "trust", "fedora-pc"); code != exitOK {
		t.Fatalf("peers trust exit = %d: %s", code, h.stderr.String())
	}
	loaded, _ := config.LoadPeers(h.paths.PeersPath())
	p, _ := loaded.GetByID("b1")
	if p.AutoApprove == nil || !p.AutoApprove.Enabled || p.AutoApprove.MaxHours != 2 || p.AutoApprove.MaxFiveHourPct != 10 {
		t.Fatalf("AutoApprove = %+v", p.AutoApprove)
	}

	// Untrust fedora-pc.
	if code := h.run(t, "", "peers", "untrust", "fedora-pc"); code != exitOK {
		t.Fatalf("peers untrust exit = %d: %s", code, h.stderr.String())
	}
	loaded, _ = config.LoadPeers(h.paths.PeersPath())
	p, _ = loaded.GetByID("b1")
	if p.AutoApprove != nil {
		t.Fatalf("expected AutoApprove nil after untrust, got %+v", p.AutoApprove)
	}

	// Start daemon with an active lease for fedora-pc and remove fedora-pc -> lease revoked too!
	exp := now.Add(time.Hour)
	store := lender.NewLeaseStore(h.paths.LeasesPath())
	if err := store.Save([]lender.LeaseRecord{{
		ID:        "lease-b1",
		PeerID:    "b1",
		Agent:     "claude",
		State:     protocol.LeaseActive,
		CreatedAt: now,
		UpdatedAt: now,
		ExpiresAt: &exp,
	}}); err != nil {
		t.Fatal(err)
	}
	d, err := service.StartDaemon(context.Background(), service.DaemonOptions{Paths: h.paths, Config: &cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	// Watch --once renders plain text (no ANSI escapes) and shows active lease.
	if code := h.run(t, "", "watch", "--once"); code != exitOK {
		t.Fatalf("watch --once exit = %d: %s", code, h.stderr.String())
	}
	if !strings.Contains(h.stdout.String(), "agent-lend watch") || !strings.Contains(h.stdout.String(), "fedora-pc") {
		t.Fatalf("watch output:\n%s", h.stdout.String())
	}
	if strings.Contains(h.stdout.String(), "\x1b") {
		t.Fatalf("watch --once leaked ANSI escapes:\n%q", h.stdout.String())
	}

	// Untrusted ANSI escapes in peer/agent names are stripped by renderWatchScreen.
	evilScreen := renderWatchScreen(&service.DaemonStatus{
		Name: "host\x1b[31m",
		Addr: ":7433",
		Leases: []service.LeaseSummary{{
			ID: "l-evil", Peer: "bad\x1b[2Jpeer", Agent: "claude\x1b[1m", State: "active",
		}},
	}, 0, "", "", false, now)
	if strings.Contains(evilScreen, "\x1b") {
		t.Fatalf("renderWatchScreen leaked ANSI escape from peer/agent: %q", evilScreen)
	}

	// Remove borrower via `peers remove fedora-pc` -> revokes peer & active lease on running daemon.
	if code := h.run(t, "", "peers", "remove", "fedora-pc"); code != exitOK {
		t.Fatalf("peers remove exit = %d: %s", code, h.stderr.String())
	}
	if rec, ok := d.Quota().GetLease("lease-b1"); !ok || rec.State != protocol.LeaseRevoked {
		t.Fatalf("expected lease-b1 revoked after peers remove, got %+v (ok=%v)", rec, ok)
	}

	// Remove lender via picker (only alice remains as active peer).
	if code := h.run(t, "1\n", "peers", "remove"); code != exitOK {
		t.Fatalf("peers remove lender exit = %d: %s", code, h.stderr.String())
	}
	loaded, _ = config.LoadPeers(h.paths.PeersPath())
	if _, ok := loaded.GetByID("l1"); ok {
		t.Fatal("expected lender alice removed from peers.json")
	}
}

func TestGate_SetModeDynamic(t *testing.T) {
	t.Parallel()
	g, err := gate.New(gate.Config{ProjectDir: t.TempDir(), Mode: gate.ModeAsk})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	if g.Mode() != gate.ModeAsk {
		t.Fatalf("initial mode = %s, want ask", g.Mode())
	}
	if err := g.SetMode(gate.ModeAuto); err != nil {
		t.Fatalf("SetMode(auto): %v", err)
	}
	if g.Mode() != gate.ModeAuto {
		t.Fatalf("updated mode = %s, want auto", g.Mode())
	}
	if err := g.SetMode("bogus"); err == nil {
		t.Fatal("expected error for invalid mode")
	}
}

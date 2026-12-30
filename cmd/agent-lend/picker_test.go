package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/service"
)

func TestPick_SelectionValidationAndCancel(t *testing.T) {
	t.Parallel()

	t.Run("default on empty Enter", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader("\n"), out: &out, err: &errBuf})
		idx, err := a.pick("Sessions:", "Pick", []string{"first", "second"}, 0)
		if err != nil || idx != 0 {
			t.Fatalf("pick = (%d, %v), want (0, nil)", idx, err)
		}
	})

	t.Run("retries invalid input then picks second", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader("99\nabc\n2\n"), out: &out, err: &errBuf})
		idx, err := a.pick("Sessions:", "Pick", []string{"first", "second"}, 0)
		if err != nil || idx != 1 {
			t.Fatalf("pick = (%d, %v), want (1, nil)", idx, err)
		}
		if !strings.Contains(errBuf.String(), "Enter a number between 1 and 2") {
			t.Errorf("expected retry hint in stderr:\n%s", errBuf.String())
		}
	})

	t.Run("destructive picker cancels on Enter or q", func(t *testing.T) {
		t.Parallel()
		for _, in := range []string{"\n", "q\n", ""} {
			var out, errBuf bytes.Buffer
			a := newApp(streams{in: strings.NewReader(in), out: &out, err: &errBuf})
			if _, err := a.pick("Active:", "Stop", []string{"a", "b"}, -1); !errors.Is(err, errPickCancelled) {
				t.Errorf("input %q: err = %v, want errPickCancelled", in, err)
			}
		}
	})

	t.Run("strips ANSI escapes from option labels", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader("1\n"), out: &out, err: &errBuf})
		if _, err := a.pick("Active:", "Pick", []string{"claude\x1b[31m @ peer\x1b[2J"}, 0); err != nil {
			t.Fatalf("pick: %v", err)
		}
		if strings.Contains(errBuf.String(), "\x1b") {
			t.Fatalf("menu leaked ANSI escape: %q", errBuf.String())
		}
	})
}

func TestUse_PickerListsMultipleActiveLeasesAndLenders(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	now := time.Now().UTC()
	exp := now.Add(2 * time.Hour)

	if err := borrower.SaveLender(h.paths.PeersPath(), config.Peer{
		ID:        "peer-alice",
		Name:      "alice",
		Role:      config.RoleLender,
		Endpoints: config.PeerEndpoints{LAN: "127.0.0.1:7433"},
		Token:     "tok-a",
	}); err != nil {
		t.Fatal(err)
	}
	if err := borrower.SaveLender(h.paths.PeersPath(), config.Peer{
		ID:        "peer-bob",
		Name:      "bob",
		Role:      config.RoleLender,
		Endpoints: config.PeerEndpoints{LAN: "127.0.0.1:7434"},
		Token:     "tok-b",
	}); err != nil {
		t.Fatal(err)
	}

	book := borrower.NewLeaseBook(h.paths.DataDir)
	if err := book.Add(borrower.BorrowedLease{
		LeaseID:   "lease-claude",
		PeerID:    "peer-alice",
		PeerName:  "alice",
		Agent:     "claude",
		GrantedAt: now.Add(-10 * time.Minute),
		ExpiresAt: &exp,
	}); err != nil {
		t.Fatal(err)
	}
	if err := book.Add(borrower.BorrowedLease{
		LeaseID:   "lease-codex",
		PeerID:    "peer-bob",
		PeerName:  "bob",
		Agent:     "codex",
		GrantedAt: now.Add(-2 * time.Minute),
		ExpiresAt: &exp,
	}); err != nil {
		t.Fatal(err)
	}

	// Bare `agent-lend use` with 2 active leases shows both + "Start a new session..."
	code := h.run(t, "q\n", "use", "--chat")
	if code != exitOK {
		t.Fatalf("use cancel exit = %d, stderr:\n%s", code, h.stderr.String())
	}
	stderr := h.stderr.String()
	for _, want := range []string{"Active sessions:", "1) codex @ bob", "2) claude @ alice", "3) Start a new session...", "Cancelled."} {
		if !strings.Contains(stderr, want) {
			t.Errorf("use picker stderr missing %q:\n%s", want, stderr)
		}
	}

	// Picking a lender when multiple lenders are paired works interactively.
	var out, errBuf bytes.Buffer
	a := newApp(streams{in: strings.NewReader("2\n"), out: &out, err: &errBuf})
	peer, err := a.resolveOrPickLender(h.paths.PeersPath(), "", "alice", true)
	if err != nil {
		t.Fatalf("resolveOrPickLender: %v", err)
	}
	if peer.Name != "bob" {
		t.Fatalf("picked lender = %q, want bob", peer.Name)
	}
}

func TestStopAndRevoke_QuickPickerForLentLeases(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-host"
	if err := config.SaveLenderConfig(h.paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}

	peers := &config.PeerStore{
		Peers: []config.Peer{
			{ID: "p-fedora", Name: "fedora-pc", Role: config.RoleBorrower},
			{ID: "p-mac", Name: "macbook", Role: config.RoleBorrower},
		},
	}
	if err := config.SavePeers(h.paths.PeersPath(), peers); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	exp := now.Add(2 * time.Hour)
	past := now.Add(-1 * time.Hour)
	store := lender.NewLeaseStore(h.paths.LeasesPath())
	if err := store.Save([]lender.LeaseRecord{
		{
			ID:        "lease-1",
			PeerID:    "p-fedora",
			Agent:     "claude",
			State:     protocol.LeaseActive,
			CreatedAt: now.Add(-15 * time.Minute),
			UpdatedAt: now.Add(-15 * time.Minute),
			ExpiresAt: &exp,
		},
		{
			ID:        "lease-2",
			PeerID:    "p-mac",
			Agent:     "codex",
			State:     protocol.LeaseActive,
			CreatedAt: now.Add(-5 * time.Minute),
			UpdatedAt: now.Add(-5 * time.Minute),
			ExpiresAt: &exp,
		},
		{
			ID:        "lease-old",
			PeerID:    "p-fedora",
			Agent:     "claude",
			State:     protocol.LeaseExpired,
			CreatedAt: now.Add(-3 * time.Hour),
			UpdatedAt: now.Add(-1 * time.Hour),
			EndedAt:   &past,
		},
	}); err != nil {
		t.Fatal(err)
	}

	d, err := service.StartDaemon(context.Background(), service.DaemonOptions{
		Paths:  h.paths,
		Config: &cfg,
	})
	if err != nil {
		t.Fatalf("StartDaemon: %v", err)
	}
	defer func() { _ = d.Stop() }()

	// 1) `agent-lend revoke` with no ID shows the 2 active leases (omitting expired) and cancels cleanly on q.
	if code := h.run(t, "q\n", "revoke"); code != exitOK {
		t.Fatalf("revoke cancel exit = %d, stderr:\n%s", code, h.stderr.String())
	}
	stderr := h.stderr.String()
	for _, want := range []string{"Active lent leases:", "1) claude -> fedora-pc", "2) codex -> macbook", "Cancelled."} {
		if !strings.Contains(stderr, want) {
			t.Errorf("revoke picker stderr missing %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "lease-old") || strings.Contains(stderr, "expired") {
		t.Errorf("revoke picker should not list expired leases:\n%s", stderr)
	}

	// 2) `agent-lend revoke` picking option 2 revokes lease-2 (codex -> macbook) without typing a lease ID.
	if code := h.run(t, "2\n", "revoke", "--reason", "need quota"); code != exitOK {
		t.Fatalf("revoke pick 2 exit = %d, stderr:\n%s", code, h.stderr.String())
	}
	if !strings.Contains(h.stdout.String(), "Revoked lease lease-2 (macbook).") {
		t.Fatalf("revoke stdout = %q", h.stdout.String())
	}

	// 3) `agent-lend stop` with only 1 active lent lease left revokes lease-1 directly without prompting!
	if code := h.run(t, "", "stop"); code != exitOK {
		t.Fatalf("stop single lent lease exit = %d, stderr:\n%s", code, h.stderr.String())
	}
	if !strings.Contains(h.stdout.String(), "Revoked lease lease-1 (fedora-pc).") {
		t.Fatalf("stop stdout = %q", h.stdout.String())
	}

	// 4) `agent-lend stop` with 0 active leases reports cleanly.
	if code := h.run(t, "", "stop"); code != exitError || !strings.Contains(h.stderr.String(), "no active leases to stop") {
		t.Fatalf("stop with none: exit=%d stderr=%q", code, h.stderr.String())
	}
}

func TestPickLeaseRequest(t *testing.T) {
	t.Parallel()

	t.Run("all defaults via Enter gives claude 1h 10pct-5h", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader("\n\n\n\n"), out: &out, err: &errBuf})
		req := protocol.LeaseRequest{Agent: "claude"}
		if err := a.pickLeaseRequest(&req, false); err != nil {
			t.Fatalf("pickLeaseRequest: %v", err)
		}
		if req.Agent != "claude" || req.MaxHours != 1 || req.FiveHourPct != 10 || req.WeeklyPct != 0 {
			t.Fatalf("got %+v, want claude 1h 5h=10 weekly=0", req)
		}
	})

	t.Run("custom duration and percentages skip agent prompt when specified", func(t *testing.T) {
		t.Parallel()
		// Duration=6 (custom 3.5), 5h=5 (custom 15%), Weekly=5 (custom 7.5%)
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader("6\n3.5\n5\n15%\n5\n7.5%\n"), out: &out, err: &errBuf})
		req := protocol.LeaseRequest{Agent: "codex"}
		if err := a.pickLeaseRequest(&req, true); err != nil {
			t.Fatalf("pickLeaseRequest: %v", err)
		}
		if strings.Contains(errBuf.String(), "Pick an agent") {
			t.Errorf("should not prompt for agent when already specified:\n%s", errBuf.String())
		}
		if req.Agent != "codex" || req.MaxHours != 3.5 || req.FiveHourPct != 15 || req.WeeklyPct != 7.5 {
			t.Fatalf("got %+v, want codex 3.5h 5h=15 weekly=7.5", req)
		}
	})

	t.Run("opencode picks provider and USD budget", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader("3\nopenrouter\n4\n"), out: &out, err: &errBuf})
		req := protocol.LeaseRequest{Agent: "claude"}
		if err := a.pickLeaseRequest(&req, false); err != nil {
			t.Fatalf("pickLeaseRequest: %v", err)
		}
		if req.Agent != "opencode" || req.Provider != "openrouter" || req.MaxHours != 0 || req.MaxUSD != 5 {
			t.Fatalf("got %+v", req)
		}
		if strings.Contains(errBuf.String(), "% of 5h window") {
			t.Errorf("opencode has no percent windows; got a %% cap prompt:\n%s", errBuf.String())
		}
	})

	t.Run("opencode only offers dollars", func(t *testing.T) {
		for _, v := range []struct {
			input string
			want  float64
		}{{"1\n", 0.50}, {"2\n", 1}, {"\n", 2}, {"4\n", 5}, {"5\n", 10}, {"6\n2.50\n", 2.50}} {
			a, out := lineApp(v.input)
			req := protocol.LeaseRequest{Agent: "opencode", Provider: "deepseek", MaxHours: 3}
			if err := a.pickLeaseRequest(&req, true); err != nil || req.MaxUSD != v.want || req.MaxHours != 3 || strings.Contains(out.String(), "Tokens") || strings.Contains(out.String(), "Turns") {
				t.Fatalf("%v: %+v %s", err, req, out)
			}
		}
	})
	t.Run("agy gets percent usage caps, never a turn cap", func(t *testing.T) {
		t.Parallel()
		// Agent=4 (agy), Duration=5 (lender default), 5h=2 (20%), weekly=3 (10%)
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader("4\n5\n2\n3\n"), out: &out, err: &errBuf})
		req := protocol.LeaseRequest{Agent: "claude"}
		if err := a.pickLeaseRequest(&req, false); err != nil {
			t.Fatalf("pickLeaseRequest: %v", err)
		}
		if req.Agent != "agy" || req.MaxHours != 0 || req.FiveHourPct != 20 || req.WeeklyPct != 10 || req.MaxTurns != 0 {
			t.Fatalf("got %+v", req)
		}
		menu := errBuf.String()
		if !strings.Contains(menu, "Usage cap (% of 5h window):") || strings.Contains(menu, "Turn cap") || strings.Contains(menu, "USD") {
			t.Fatalf("agy menu:\n%s", menu)
		}
	})

	t.Run("request asks the lender before showing the picker", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		if err := borrower.SaveLender(h.paths.PeersPath(), config.Peer{
			ID:        "peer-alice",
			Name:      "alice",
			Role:      config.RoleLender,
			Endpoints: config.PeerEndpoints{LAN: "127.0.0.1:1"},
			Token:     "tok-a",
		}); err != nil {
			t.Fatal(err)
		}
		// The picker needs the lender's list of lendable agents, so an
		// unreachable lender fails before any question is asked.
		if code := h.run(t, "1\nq\n", "request"); code != exitError {
			t.Fatalf("request exit = %d, stderr:\n%s", code, h.stderr.String())
		}
		if strings.Contains(h.stderr.String(), "Agent:") || strings.Contains(h.stderr.String(), "Duration:") {
			t.Errorf("picker shown before the lender answered:\n%s", h.stderr.String())
		}
	})
}

func TestNativeUsePicksBeforeDial(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	h := newHarness(t)
	for _, name := range []string{"alice", "bob"} {
		if err := borrower.SaveLender(h.paths.PeersPath(), config.Peer{ID: name + "-id", Name: name, Role: config.RoleLender, Token: "fake", Endpoints: config.PeerEndpoints{LAN: "127.0.0.1:1"}}); err != nil {
			t.Fatal(err)
		}
	}
	book := borrower.NewLeaseBook(h.paths.DataDir)
	for i, agent := range []string{"claude", "codex"} {
		if err := book.Add(borrower.BorrowedLease{LeaseID: agent, Agent: agent, PeerID: "alice-id", PeerName: "alice", Mode: protocol.ModeProxy, GrantedAt: time.Now().Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name, input string
		args, want  []string
	}{
		{"two leases", "q\n", []string{"use", "--peer", "alice"}, []string{"codex @ alice", "claude @ alice", "Start a new session"}},
		{"one match, other lender", "2\nq\n", []string{"borrow", "codex"}, []string{"codex @ alice", "Paired lenders:", "bob"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if code := h.run(t, tt.input, tt.args...); code != exitOK {
				t.Fatalf("exit %d: %s", code, h.stderr.String())
			}
			for _, want := range tt.want {
				if !strings.Contains(h.stderr.String(), want) {
					t.Fatalf("missing %q in %s", want, h.stderr.String())
				}
			}
		})
	}
}

func TestLentWeeklyOnlyStatus(t *testing.T) {
	l := service.LeaseSummary{Agent: "codex", Proxy: true, WeeklyCapPct: 10, WeeklyKnown: true, UsedWeeklyPct: 1.4}
	got := formatLentOption(l, false)
	if !strings.Contains(got, "estimated usage, wk 1.4%/10%") || strings.Contains(got, "5h") {
		t.Fatal(got)
	}
	l.FiveHourCapPct = 20
	if got := formatLentOption(l, false); !strings.Contains(got, "5h pending/20%") {
		t.Fatal(got)
	}
}

func TestLentIncompleteUsage(t *testing.T) {
	l := service.LeaseSummary{
		Agent: "codex", Proxy: true, State: string(protocol.LeaseActive),
		WeeklyKnown: true, WeeklyCapPct: 5,
		TokenUsage: protocol.TokenUsage{Requests: 1, Incomplete: 1},
	}
	if got := formatLentOption(l, false); !strings.Contains(got, "generation blocked") || strings.Contains(got, "no change") {
		t.Fatal(got)
	}
	l.WeeklyCapPct = 0
	if got := formatLentOption(l, false); strings.Contains(got, "blocked") || strings.Contains(got, "no change") {
		t.Fatal(got)
	}
}

type sizedRawTerm struct {
	fakeRawTerm
	cols, rows uint16
}

func (s *sizedRawTerm) Size() (uint16, uint16) { return s.cols, s.rows }

func TestPickRawPaginationAndPageKeys(t *testing.T) {
	t.Parallel()
	opts := make([]string, 12)
	for i := range opts {
		opts[i] = "session-" + string(rune('a'+i))
	}

	// Small terminal (rows=8 -> pageSize=4): PgDn jumps by 4, PgUp jumps back,
	// pressing "5" is ignored because len(opts) > 9 (no mismatched 1-9 hotkeys).
	var out, errBuf bytes.Buffer
	a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
	term := &sizedRawTerm{
		fakeRawTerm: fakeRawTerm{chunks: [][]byte{
			[]byte("5"),       // ignored since len > 9
			[]byte("\x1b[6~"), // pgdn -> index 4
			[]byte("\x1b[6~"), // pgdn -> index 8
			[]byte("\x1b[5~"), // pgup -> index 4
			[]byte("\x1b[B"),  // down -> index 5
			[]byte("\r"),      // enter -> 5
		}},
		cols: 100,
		rows: 8,
	}
	idx, err := a.pickRaw(term, "Borrowed sessions:", opts, 0)
	if err != nil || idx != 5 {
		t.Fatalf("pickRaw paginated = (%d, %v), want (5, nil)", idx, err)
	}
	rendered := term.out.String()
	if !strings.Contains(rendered, "PgUp/PgDn") || !strings.Contains(rendered, "▼") || !strings.Contains(rendered, "▲") {
		t.Fatalf("expected pagination hint and scroll indicators in output:\n%s", rendered)
	}

	// PgDn lands on last enabled item when trailing items are disabled; PgUp lands on first enabled item when leading items are disabled.
	disabled := []bool{true, true, false, false, false, false, true, true}
	opts8 := []string{"d0", "d1", "e2", "e3", "e4", "e5", "d6", "d7"}
	term2 := &sizedRawTerm{
		fakeRawTerm: fakeRawTerm{chunks: [][]byte{
			[]byte("\x1b[6~"), // pgdn from 2 -> target 6 (disabled), scans back to 5
			[]byte("\r"),
		}},
		cols: 80,
		rows: 8,
	}
	idx, err = a.pickRawSome(term2, "Pick:", opts8, disabled, 2)
	if err != nil || idx != 5 {
		t.Fatalf("pickRawSome pgdn with trailing disabled = (%d, %v), want (5, nil)", idx, err)
	}

	term3 := &sizedRawTerm{
		fakeRawTerm: fakeRawTerm{chunks: [][]byte{
			[]byte("\x1b[5~"), // pgup from 5 -> target 1 (disabled), scans forward to 2
			[]byte("\r"),
		}},
		cols: 80,
		rows: 8,
	}
	idx, err = a.pickRawSome(term3, "Pick:", opts8, disabled, 5)
	if err != nil || idx != 2 {
		t.Fatalf("pickRawSome pgup with leading disabled = (%d, %v), want (2, nil)", idx, err)
	}

	// Narrow terminal truncation never leaves untruncated text when maxRunes <= 0.
	if got := truncateMenuRunes("very-long-option", 0); got != "" {
		t.Fatalf("truncateMenuRunes(0) = %q, want empty", got)
	}
	if got := truncateMenuRunes("very-long-option", -3); got != "" {
		t.Fatalf("truncateMenuRunes(-3) = %q, want empty", got)
	}
}

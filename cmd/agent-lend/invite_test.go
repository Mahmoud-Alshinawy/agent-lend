package main

import (
	"context"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/service"
)

var joinLineRE = regexp.MustCompile(`(?m)^  (agent-lend join \S+)$`)

// joinArgs returns the arguments of the join command an invite printed.
func joinArgs(t *testing.T, inviteOut string) []string {
	t.Helper()
	m := joinLineRE.FindAllStringSubmatch(inviteOut, -1)
	if len(m) != 1 {
		t.Fatalf("invite should print exactly one join command:\n%s", inviteOut)
	}
	return strings.Fields(m[0][1])[1:]
}

// pairWith pairs borrowerSide with lenderSide's running daemon in one paste.
func pairWith(t *testing.T, lenderSide, borrowerSide *harness) {
	t.Helper()
	if code := lenderSide.run(t, "", "invite"); code != exitOK {
		t.Fatalf("invite: %s", lenderSide.stderr.String())
	}
	if code := borrowerSide.run(t, "", joinArgs(t, lenderSide.stdout.String())...); code != exitOK {
		t.Fatalf("join: %s", borrowerSide.stderr.String())
	}
}

func TestInviteToken_RoundTrip(t *testing.T) {
	t.Parallel()
	p := &service.PairInfo{
		Code:      "SECRET-1234",
		ExpiresAt: time.Now().Add(10 * time.Minute),
		Name:      "my desktop",
		LAN:       "192.168.1.5:7433",
		Tailscale: "100.64.0.1:7433",
		SPKIPin:   "sha256:abcdef",
	}
	tok := encodeInviteToken(p)
	if !isInviteToken(tok) || strings.ContainsAny(tok, " \t\n'\"") {
		t.Fatalf("token is not one shell-safe word: %q", tok)
	}
	want := invitePayload{Name: "my desktop", LAN: "192.168.1.5:7433", Tailscale: "100.64.0.1:7433", Pin: "sha256:abcdef", Code: "SECRET-1234"}
	for _, in := range []string{tok, "  agent-lend join " + tok + "\n", `"` + tok + `"`} {
		got, err := decodeInviteToken(in)
		if err != nil || got != want {
			t.Fatalf("decode(%q) = %+v, %v", in, got, err)
		}
	}
	cmd, ok := inviteCommand(p)
	if !ok || cmd != "agent-lend join "+tok {
		t.Errorf("inviteCommand = %q, %v", cmd, ok)
	}
	p.LAN, p.Tailscale = "", ""
	if cmd, ok := inviteCommand(p); ok || !strings.HasSuffix(cmd, " --lan <lender-host:port>") {
		t.Errorf("no-address inviteCommand = %q, %v", cmd, ok)
	}
}

func TestDecodeInvite_ErrorsNeverEchoTheInvite(t *testing.T) {
	t.Parallel()
	enc := func(js string) string { return inviteTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(js)) }
	for _, tt := range []struct{ in, want string }{
		{"alend1:SECRET!!!not-base64", "isn't a valid agent-lend invite"},
		{enc(`{"c":"SECRET-1","p":`), "isn't a valid agent-lend invite"},
		{enc(`{"c":"SECRET-1","l":"h:1"}`), "missing the lender's certificate pin"},
		{enc(`{"p":"sha256:SECRETPIN","l":"h:1"}`), "no pairing code"},
		{"SECRET-1234", "isn't a valid agent-lend invite"},
		{inviteTokenPrefix + strings.Repeat("A", maxInviteTokenLen), "isn't a valid agent-lend invite"},
	} {
		_, err := decodeInviteToken(tt.in)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("decode: err = %v, want %q", err, tt.want)
			continue
		}
		if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "alend1:A") {
			t.Errorf("error echoes the invite: %v", err)
		}
	}
}

func TestJoin_RejectsOverridesAndBadInvitesBeforeDialing(t *testing.T) {
	t.Parallel()
	tok := encodeInviteToken(&service.PairInfo{Code: "SECRET-9", Name: "box", LAN: "127.0.0.1:1", SPKIPin: "sha256:" + strings.Repeat("ab", 32)})
	noAddr := encodeInviteToken(&service.PairInfo{Code: "SECRET-9", Name: "box", SPKIPin: "sha256:" + strings.Repeat("ab", 32)})
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"extra code", []string{"join", tok, "OTHER-CODE"}, "already contains the pairing code"},
		{"conflicting pin", []string{"join", tok, "--pin", "sha256:" + strings.Repeat("cd", 32)}, "--pin does not match"},
		{"malformed pin", []string{"join", tok, "--pin", "nope"}, "--pin does not match"},
		{"no address", []string{"join", noAddr}, "add --lan <lender-host:port>"},
		{"not an invite", []string{"join", "alend1:%%%"}, "isn't a valid agent-lend invite"},
		{"bare code", []string{"join", "SECRET-9"}, "join needs the invite"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			if code := h.run(t, "", tt.args...); code != exitUsage {
				t.Fatalf("exit %d, want usage error; stderr:\n%s", code, h.stderr.String())
			}
			out := h.stdout.String() + h.stderr.String()
			if !strings.Contains(out, tt.want) {
				t.Errorf("stderr missing %q:\n%s", tt.want, out)
			}
			for _, arg := range tt.args[1:] {
				if len(arg) > 6 && !strings.HasPrefix(arg, "--") && strings.Contains(out, arg) {
					t.Errorf("output echoes %q:\n%s", arg, out)
				}
			}
			if strings.Contains(out, "SECRET") {
				t.Errorf("output echoes the pairing code:\n%s", out)
			}
		})
	}
}

func startTestLender(t *testing.T, h *harness) *service.Daemon {
	t.Helper()
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender box"
	d, err := service.StartDaemon(context.Background(), service.DaemonOptions{
		Paths:  h.paths,
		Config: &cfg,
		Lender: lender.DaemonOptions{Platform: approveAll{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop() })
	return d
}

func TestInviteJoin_OnePasteSingleUse(t *testing.T) {
	t.Parallel()
	lenderSide := newHarness(t)
	startTestLender(t, lenderSide)

	if code := lenderSide.run(t, "", "invite"); code != exitOK {
		t.Fatalf("invite: %s", lenderSide.stderr.String())
	}
	out := lenderSide.stdout.String()
	for _, want := range []string{"single use, expires ", "Share it privately"} {
		if !strings.Contains(out, want) {
			t.Errorf("invite output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(strings.ToLower(out), "pairing code") || strings.Contains(out, "--pin") {
		t.Errorf("invite shows a separate code or flags:\n%s", out)
	}
	args := joinArgs(t, out)

	// A borrower that already has a lender keeps it.
	borrowerSide := newHarness(t)
	existing := config.Peer{ID: "peer-old", Name: "old lender", Role: config.RoleLender, Endpoints: config.PeerEndpoints{LAN: "10.0.0.9:7433"}, SPKIPin: "sha256:" + strings.Repeat("ef", 32), Token: "tok-old"}
	if err := borrower.SaveLender(borrowerSide.paths.PeersPath(), existing); err != nil {
		t.Fatal(err)
	}
	// Empty stdin: the join must not ask anything.
	if code := borrowerSide.run(t, "", args...); code != exitOK {
		t.Fatalf("join exit %d: %s", code, borrowerSide.stderr.String())
	}
	if s := borrowerSide.stderr.String(); strings.Contains(s, ": ") || strings.Contains(strings.ToLower(s), "code") {
		t.Errorf("join prompted:\n%s", s)
	}
	peers, err := config.LoadPeers(borrowerSide.paths.PeersPath())
	if err != nil || len(peers.Peers) != 2 {
		t.Fatalf("borrower peers = %+v, %v", peers, err)
	}
	for _, p := range peers.Peers {
		if p.ID != existing.ID && (p.Name != "lender box" || p.Token == "" || !strings.HasPrefix(p.SPKIPin, "sha256:")) {
			t.Errorf("new lender = %+v", p)
		}
	}

	// Replaying the same invite fails at the lender, without echoing it.
	replay := newHarness(t)
	if code := replay.run(t, "", args...); code != exitError {
		t.Fatalf("replay exit %d: %s", code, replay.stderr.String())
	}
	msg := replay.stderr.String()
	if !strings.Contains(msg, "the lender refused this invite") || strings.Contains(msg, "alend1:") {
		t.Errorf("replay error:\n%s", msg)
	}
	if _, err := config.LoadPeers(replay.paths.PeersPath()); err == nil {
		if p, _ := config.LoadPeers(replay.paths.PeersPath()); len(p.Peers) != 0 {
			t.Errorf("replay saved a lender: %+v", p.Peers)
		}
	}

	// Pasting the whole command into an interactive join: one prompt only.
	if code := lenderSide.run(t, "", "invite"); code != exitOK {
		t.Fatalf("second invite: %s", lenderSide.stderr.String())
	}
	pasted := newHarness(t)
	line := "  agent-lend join " + strings.Join(joinArgs(t, lenderSide.stdout.String())[1:], " ") + "  \n"
	if code := pasted.run(t, line, "join"); code != exitOK {
		t.Fatalf("interactive join exit %d: %s", code, pasted.stderr.String())
	}
	if n := strings.Count(pasted.stderr.String(), ": "); n != 1 {
		t.Errorf("interactive join asked %d questions, want 1:\n%s", n, pasted.stderr.String())
	}

	// The lender kept both borrowers.
	lp, err := config.LoadPeers(lenderSide.paths.PeersPath())
	if err != nil || len(lp.Peers) != 2 {
		t.Errorf("lender peers = %+v, %v", lp, err)
	}

	// A matching --pin is accepted.
	if code := lenderSide.run(t, "", "invite"); code != exitOK {
		t.Fatal(lenderSide.stderr.String())
	}
	third := joinArgs(t, lenderSide.stdout.String())
	payload, _ := decodeInviteToken(third[1])
	if code := newHarness(t).run(t, "", append(third, "--pin", payload.Pin)...); code != exitOK {
		t.Errorf("join with a matching --pin failed")
	}
}

func TestWatchScreen_InviteCommandOnItsOwnLine(t *testing.T) {
	t.Parallel()
	cmd, _ := inviteCommand(&service.PairInfo{Code: "C-1", Name: "box", LAN: "127.0.0.1:7433", SPKIPin: "sha256:aa"})
	notice := "Invite (single use, until 12:00; share privately):\n" + cmd
	screen := renderWatchScreen(&service.DaemonStatus{}, 0, notice, "", true, time.Now())
	plain := regexp.MustCompile("\x1b\\[[0-9;]*m").ReplaceAllString(screen, "")
	if !regexp.MustCompile("(?m)^" + regexp.QuoteMeta(cmd) + "$").MatchString(plain) {
		t.Errorf("join command not on a line of its own:\n%s", plain)
	}
}

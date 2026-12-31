package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/config"
)

func TestParse_HonorsPOSIXDoubleDashTerminator(t *testing.T) {
	t.Parallel()
	a := newApp(streams{in: strings.NewReader(""), out: &bytes.Buffer{}, err: &bytes.Buffer{}})

	fs := a.flags("test", "")
	verbose := fs.Bool("v", false, "")
	reason := fs.String("reason", "", "")

	pos, err := parse(fs, []string{"--", "foo", "-v", "--reason", "bar"})
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if *verbose || *reason != "" {
		t.Fatalf("flags after -- were parsed: v=%v reason=%q", *verbose, *reason)
	}
	want := []string{"foo", "-v", "--reason", "bar"}
	if strings.Join(pos, "|") != strings.Join(want, "|") {
		t.Fatalf("pos = %v, want %v", pos, want)
	}

	// Flag whose value is literally "--" must NOT terminate subsequent flag parsing.
	fs2 := a.flags("test2", "")
	verbose2 := fs2.Bool("v", false, "")
	reason2 := fs2.String("reason", "", "")
	pos2, err := parse(fs2, []string{"--reason", "--", "item", "-v"})
	if err != nil {
		t.Fatalf("parse2 failed: %v", err)
	}
	if *reason2 != "--" || !*verbose2 {
		t.Fatalf("expected reason=\"--\" and v=true, got reason=%q v=%v", *reason2, *verbose2)
	}
	if len(pos2) != 1 || pos2[0] != "item" {
		t.Fatalf("pos2 = %v, want [item]", pos2)
	}
}

func TestExtractInviteToken_StripsTrailingCodeAndQuotes(t *testing.T) {
	t.Parallel()
	if got := extractInviteToken(`alend1:abc123 654321`); got != "alend1:abc123" {
		t.Fatalf("got %q, want alend1:abc123", got)
	}
	if got := extractInviteToken(`"alend1:abc123"`); got != "alend1:abc123" {
		t.Fatalf("got %q, want alend1:abc123", got)
	}
}

func TestConfigSet_ValidatesReservePctBounds(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for _, bad := range []string{"0", "100", "-5"} {
		if code := h.run(t, "", "config", "set", "lender.reserve_pct", bad); code != exitUsage {
			t.Errorf("reserve_pct=%s exit = %d, want exitUsage (%d)", bad, code, exitUsage)
		}
	}
	if code := h.run(t, "", "config", "set", "lender.reserve_pct", "25"); code != exitOK {
		t.Fatalf("reserve_pct=25 exit = %d, stderr=%s", code, h.stderr.String())
	}
}

func TestPeersRemove_AmbiguousNameListsChoices(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	store := config.NewPeerStore()
	_ = store.Upsert(config.Peer{ID: "peer-borrower-1", Name: "laptop", Role: config.RoleBorrower, TokenHash: "h1"})
	_ = store.Upsert(config.Peer{ID: "peer-lender-1", Name: "laptop", Role: config.RoleLender, Token: "t1"})
	if err := config.SavePeers(h.paths.PeersPath(), store); err != nil {
		t.Fatal(err)
	}

	if code := h.run(t, "2\n", "peers", "remove", "laptop"); code == exitOK {
		t.Fatal("peers remove acted on an ambiguous name")
	}
	for _, want := range []string{"more than one", "peer-borrower-1", "peer-lender-1"} {
		if !strings.Contains(h.stderr.String(), want) {
			t.Fatalf("stderr has no %q:\n%s", want, h.stderr.String())
		}
	}
	if code := h.run(t, "", "peers", "remove", "peer-lender-1"); code != exitOK {
		t.Fatalf("remove by ID exit = %d, stderr:\n%s", code, h.stderr.String())
	}
	after, err := config.LoadPeers(h.paths.PeersPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Peers) != 1 || after.Peers[0].ID != "peer-borrower-1" || after.Peers[0].Revoked {
		t.Fatalf("peers left = %+v, want only peer-borrower-1", after.Peers)
	}
}

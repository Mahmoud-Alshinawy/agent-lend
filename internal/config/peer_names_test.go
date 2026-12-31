package config

import (
	"errors"
	"strings"
	"testing"
)

func TestCleanPeerName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"alice":                   "alice",
		"  my \t laptop\n":        "my laptop",
		"\u202eecila\u202c":       "ecila",
		"al\u200b\u00adice\x07":   "alice",
		"\u200b\u3164\u200d \x00": "",
		"محمد é":                  "محمد é",
		"👩\u200d💻 box":            "👩\u200d💻 box",
	} {
		if got := CleanPeerName(in); got != want {
			t.Errorf("CleanPeerName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSamePeerName(t *testing.T) {
	t.Parallel()
	for _, same := range []string{"ALICE box", " alice  box ", "ali\u200dce box", "alice\u00a0box", "alice box\ufe0f", "alice bo\x00x"} {
		if !SamePeerName("alice box", same) {
			t.Errorf("%q reads differently from alice box", same)
		}
	}
	for _, other := range []string{"alicebox", "alice box (2)", "bob", ""} {
		if SamePeerName("alice box", other) {
			t.Errorf("%q reads the same as alice box", other)
		}
	}
}

func TestDistinctName(t *testing.T) {
	t.Parallel()
	s := &PeerStore{Peers: []Peer{
		{ID: "1", Name: "alice", Role: RoleLender, SPKIPin: "sha256:a"},
		{ID: "2", Name: "Alice (2)", Role: RoleBorrower},
		{ID: "3", Name: "gone", Role: RoleBorrower, Revoked: true},
	}}
	nobody := func(Peer) bool { return false }
	for want, got := range map[string]string{"alice": "alice (3)", "alice (2)": "alice (3)", "bob": "bob", "gone": "gone"} {
		if name := s.DistinctName(want, nobody); name != got {
			t.Errorf("DistinctName(%q) = %q, want %q", want, name, got)
		}
	}
	if name := s.DistinctName("ALICE", (Peer{SPKIPin: "SHA256:A"}).SameMachine); name != "ALICE" {
		t.Errorf("the machine's own name became %q", name)
	}
}

func TestFindPeers(t *testing.T) {
	t.Parallel()
	peers := []Peer{
		{ID: "a1", Name: "alice", Role: RoleLender, SPKIPin: "sha256:a"},
		{ID: "a2", Name: "alice", Role: RoleBorrower, SPKIPin: "sha256:a"},
		{ID: "b1", Name: "bob", Role: RoleBorrower},
		{ID: "b2", Name: "Bob", Role: RoleBorrower},
	}
	ids := func(ps []Peer) string {
		var out []string
		for _, p := range ps {
			out = append(out, p.ID)
		}
		return strings.Join(out, ",")
	}
	for in, want := range map[string]string{"Alice": "a1,a2", "a2": "a2", "b1": "b1", "carol": "", "": ""} {
		if got, err := FindPeers(peers, in); err != nil || ids(got) != want {
			t.Errorf("FindPeers(%q) = %s, %v; want %s", in, ids(got), err, want)
		}
	}
	// Two records without a key may be two people.
	if _, err := FindPeers(peers, "bob"); !errors.Is(err, ErrAmbiguousPeer) || !strings.Contains(err.Error(), "b1") || !strings.Contains(err.Error(), "b2") {
		t.Errorf("err = %v, want both IDs", err)
	}
}

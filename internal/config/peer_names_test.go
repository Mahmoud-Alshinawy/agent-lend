package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	long := strings.Repeat("a", 64)
	s.Peers = append(s.Peers, Peer{ID: "4", Name: long, Role: RoleBorrower})
	if name := s.DistinctName(long, nobody); name != long[:60]+" (2)" || CleanPeerName(name) != name {
		t.Errorf("long name became %q", name)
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

func TestLoadPeers_CleansNamesSavedByOlderVersions(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "peers.json")
	raw, _ := json.Marshal(PeerStore{Version: 1, Peers: []Peer{
		{ID: "p1", Name: "bob\nDuration: 5m\u202e", Role: RoleBorrower},
		{ID: "p2", Name: "\u200b\n", Role: RoleBorrower},
		{ID: "p3", Name: strings.Repeat("x", 5000), Role: RoleLender},
	}})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := LoadPeers(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"bob Duration: 5m", "p2", strings.Repeat("x", 64)} {
		if got := store.Peers[i].Name; got != want {
			t.Errorf("name %d = %q, want %q", i, got, want)
		}
	}
}

func TestPeerNames_OneEncodingPerName(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ saved, other, want string }{
		{"Jos\u00e9", "Jose\u0301", "Jos\u00e9"},
		{"Jos\u00e9", "JOSE\u0301", "JOS\u00c9"},
		{"Jos\u00e9", "Jose\u200b\u0301", "Jos\u00e9"},
		{"Jos\u00e9", "Jose\u200d\u0301", "Jose\u200d\u0301"},
		{"bob", "\uff42\uff4f\uff42", "bob"},
		{"\u01f0", "J\u030c", "J\u030c"},
		{"\ud55c", "\u1112\u1161\u11ab", "\ud55c"},
		{"\u1ec7", "e\u0302\u0323", "\u1ec7"},
	} {
		if !SamePeerName(tt.saved, tt.other) {
			t.Errorf("%+q and %+q read the same but count as different", tt.saved, tt.other)
		}
		got := CleanPeerName(tt.other)
		if got != tt.want || CleanPeerName(got) != got {
			t.Errorf("CleanPeerName(%+q) = %+q, want %+q", tt.other, got, tt.want)
		}
		s := &PeerStore{Peers: []Peer{{ID: "1", Name: tt.saved, SPKIPin: "k1"}}}
		if name := s.DistinctName(got, func(Peer) bool { return false }); !strings.HasSuffix(name, " (2)") {
			t.Errorf("a second machine called %+q was saved as %+q", tt.other, name)
		}
	}
	// Names in any script stay as written, and different ones stay different.
	names := []string{"Jose", "Jos\u00e9", "محمود", "मोहित", "山田さん", "한국", "Ольга", "Ελένη", "👩\u200d💻", "สมชาย", "က\u103cည်"}
	for i, a := range names {
		if got := CleanPeerName(a); got != a {
			t.Errorf("CleanPeerName(%q) = %+q", a, got)
		}
		for _, b := range names[i+1:] {
			if SamePeerName(a, b) {
				t.Errorf("%q and %q count as the same", a, b)
			}
		}
	}
}

// default_peer keeps the name as an older version saved it.
func TestFindPeers_NameSavedByAnOlderVersion(t *testing.T) {
	t.Parallel()
	for _, old := range []string{"Jose\u0301", strings.Repeat("long ", 20)} {
		peers := []Peer{{ID: "1", Name: CleanPeerName(old)}, {ID: "2", Name: "bob"}}
		if got, err := FindPeers(peers, old); err != nil || len(got) != 1 || got[0].ID != "1" {
			t.Errorf("FindPeers(%q) = %+v, %v", old, got, err)
		}
	}
}

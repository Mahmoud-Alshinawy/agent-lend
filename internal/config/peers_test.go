package config

import (
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestPeerEndpoints_Ordered(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		endpoints       PeerEndpoints
		preferTailscale bool
		want            []string
	}{
		{
			name:            "prefer LAN",
			endpoints:       PeerEndpoints{LAN: "192.168.1.10:7433", Tailscale: "100.64.0.2:7433"},
			preferTailscale: false,
			want:            []string{"192.168.1.10:7433", "100.64.0.2:7433"},
		},
		{
			name:            "prefer Tailscale",
			endpoints:       PeerEndpoints{LAN: "192.168.1.10:7433", Tailscale: "100.64.0.2:7433"},
			preferTailscale: true,
			want:            []string{"100.64.0.2:7433", "192.168.1.10:7433"},
		},
		{
			name:            "deduplicates identical",
			endpoints:       PeerEndpoints{LAN: "100.64.0.2:7433", Tailscale: "100.64.0.2:7433"},
			preferTailscale: false,
			want:            []string{"100.64.0.2:7433"},
		},
		{
			name:            "only tailscale",
			endpoints:       PeerEndpoints{Tailscale: "box.ts.net:7433"},
			preferTailscale: false,
			want:            []string{"box.ts.net:7433"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.endpoints.Ordered(tt.preferTailscale)
			if !slices.Equal(got, tt.want) {
				t.Errorf("Ordered() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPeerStore_CRUDAndPersistence(t *testing.T) {
	t.Parallel()

	store := NewPeerStore()
	now := time.Now().UTC().Truncate(time.Second)
	peer := Peer{
		ID:        "peer-1",
		Name:      "Workstation",
		Role:      RoleLender,
		Endpoints: PeerEndpoints{LAN: "192.168.1.50:7433", Tailscale: "100.64.1.5:7433"},
		SPKIPin:   "sha256:0123456789abcdef",
		Token:     "secret-bearer-token",
		AddedAt:   now,
	}

	if err := store.Upsert(peer); err != nil {
		t.Fatalf("Upsert() error = %v", err)
	}

	path := filepath.Join(t.TempDir(), "peers.json")
	if err := SavePeers(path, store); err != nil {
		t.Fatalf("SavePeers() error = %v", err)
	}

	loaded, err := LoadPeers(path)
	if err != nil {
		t.Fatalf("LoadPeers() error = %v", err)
	}
	if loaded.Version != PeersSchemaVersion {
		t.Errorf("Version = %d, want %d", loaded.Version, PeersSchemaVersion)
	}

	if _, ok := loaded.GetByID("peer-1"); !ok {
		t.Fatal("GetByID(peer-1) not found")
	}
	if got, err := FindPeers(loaded.Peers, "workstation"); err != nil || len(got) != 1 {
		t.Fatal("FindPeers(workstation) case-insensitive match failed")
	}
	if _, ok := loaded.GetBySPKI("sha256:0123456789abcdef"); !ok {
		t.Fatal("GetBySPKI() not found")
	}

	if !loaded.SetRevoked("peer-1", true) {
		t.Fatal("SetRevoked() returned false")
	}
	got, _ := loaded.GetByID("peer-1")
	if !got.Revoked {
		t.Error("expected peer to be marked revoked")
	}

	if !loaded.Remove("peer-1") {
		t.Fatal("Remove() returned false")
	}
	if len(loaded.Peers) != 0 {
		t.Errorf("expected empty store, got %d peers", len(loaded.Peers))
	}
}

func TestPeer_ValidateRejectsTokenAndHashTogether(t *testing.T) {
	t.Parallel()

	bad := Peer{
		ID:        "peer-2",
		Name:      "Laptop",
		Role:      RoleBorrower,
		Token:     "plaintext",
		TokenHash: "deadbeef",
	}
	if err := bad.Validate(); err == nil {
		t.Error("Validate() succeeded with both Token and TokenHash, want error")
	}
}

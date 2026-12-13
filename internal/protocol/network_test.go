package protocol

import (
	"context"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type fakeFileInfo struct{ dir bool }

func (f fakeFileInfo) Name() string       { return "tailscale" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return 0o755 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

func TestFormatEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		host string
		port int
		want string
	}{
		{name: "ipv4", host: "192.168.1.5", port: 7433, want: "192.168.1.5:7433"},
		{name: "ipv6", host: "fd7a:115c:a1e0::1", port: 7433, want: "[fd7a:115c:a1e0::1]:7433"},
		{name: "dns", host: "lender.ts.net", port: 7433, want: "lender.ts.net:7433"},
		{name: "empty host", host: "", port: 7433, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := FormatEndpoint(tt.host, tt.port); got != tt.want {
				t.Errorf("FormatEndpoint(%q, %d) = %q, want %q", tt.host, tt.port, got, tt.want)
			}
		})
	}
}

func TestFindTailscaleBinary(t *testing.T) {
	t.Parallel()

	notFound := func(string) (string, error) { return "", errors.New("not found") }
	winPF := filepath.Join("C:", "Program Files")

	tests := []struct {
		name     string
		goos     string
		existing string
		env      map[string]string
		want     string
		wantOK   bool
	}{
		{
			name:     "darwin app bundle fallback",
			goos:     "darwin",
			existing: "/Applications/Tailscale.app/Contents/MacOS/Tailscale",
			want:     "/Applications/Tailscale.app/Contents/MacOS/Tailscale",
			wantOK:   true,
		},
		{
			name:     "windows program files fallback",
			goos:     "windows",
			env:      map[string]string{"ProgramFiles": winPF},
			existing: filepath.Join(winPF, "Tailscale", "tailscale.exe"),
			want:     filepath.Join(winPF, "Tailscale", "tailscale.exe"),
			wantOK:   true,
		},
		{
			name:     "linux usr bin fallback",
			goos:     "linux",
			existing: "/usr/bin/tailscale",
			want:     "/usr/bin/tailscale",
			wantOK:   true,
		},
		{
			name:   "not installed",
			goos:   "linux",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			statFn := func(p string) (os.FileInfo, error) {
				if p == tt.existing {
					return fakeFileInfo{}, nil
				}
				return nil, os.ErrNotExist
			}
			got, ok := FindTailscaleBinary(tt.goos, notFound, statFn, func(k string) string { return tt.env[k] })
			if ok != tt.wantOK || got != tt.want {
				t.Errorf("FindTailscaleBinary() = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestDetectEndpoints(t *testing.T) {
	t.Parallel()

	tsJSON := []byte(`{
		"BackendState": "Running",
		"Self": {
			"TailscaleIPs": ["100.88.12.34", "fd7a:115c:a1e0::1"],
			"DNSName": "desktop.tail1234.ts.net.",
			"Online": true
		}
	}`)

	addrs := []netip.Addr{
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("169.254.1.2"),
		netip.MustParseAddr("100.88.12.34"), // CGNAT excluded from LAN
		netip.MustParseAddr("192.168.1.42"),
		netip.MustParseAddr("10.0.0.7"),
	}

	got := detectEndpoints(
		context.Background(),
		"linux",
		func() ([]netip.Addr, error) { return addrs, nil },
		func(string) (string, error) { return "/usr/bin/tailscale", nil },
		func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		func(string) string { return "" },
		func(context.Context, string, ...string) ([]byte, error) { return tsJSON, nil },
	)

	wantLAN := []string{"192.168.1.42", "10.0.0.7"}
	if !slices.Equal(got.LANIPs, wantLAN) {
		t.Errorf("LANIPs = %v, want %v", got.LANIPs, wantLAN)
	}
	if got.PreferredLAN != "192.168.1.42" {
		t.Errorf("PreferredLAN = %q, want 192.168.1.42", got.PreferredLAN)
	}
	if got.TailscaleIP != "100.88.12.34" {
		t.Errorf("TailscaleIP = %q, want 100.88.12.34", got.TailscaleIP)
	}
	if got.TailscaleDNS != "desktop.tail1234.ts.net" {
		t.Errorf("TailscaleDNS = %q, want desktop.tail1234.ts.net", got.TailscaleDNS)
	}
	if !got.TailscaleOnline {
		t.Error("TailscaleOnline = false, want true")
	}
}

func TestPreferRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, src, want string }{
		{"wifi after VMware", "192.168.1.20", "192.168.1.20"},
		{"route disappeared", "192.168.9.1", "192.168.7.1"},
		{"tailnet excluded", "100.100.0.1", "192.168.7.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addrs := []netip.Addr{netip.MustParseAddr("192.168.7.1"), netip.MustParseAddr("192.168.165.1"), netip.MustParseAddr("192.168.1.20"), netip.MustParseAddr("100.100.0.1")}
			preferRoute(addrs, netip.MustParseAddr(tc.src))
			all, got := selectLANIPs(addrs)
			if got != tc.want || len(all) != 3 || !slices.Contains(all, "192.168.1.20") {
				t.Fatalf("preferred=%s, all=%v", got, all)
			}
		})
	}
}

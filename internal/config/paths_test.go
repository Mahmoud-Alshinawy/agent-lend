package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestResolvePaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		goos          string
		env           map[string]string
		homeDir       string
		userConfigDir string
		userConfigErr error
		wantConfigDir string
		wantDataDir   string
		wantErr       bool
	}{
		{
			name:          "linux xdg overrides",
			goos:          "linux",
			env:           map[string]string{"XDG_CONFIG_HOME": "/xdg/cfg", "XDG_DATA_HOME": "/xdg/data"},
			homeDir:       "/home/alice",
			userConfigDir: "/home/alice/.config",
			wantConfigDir: filepath.Join("/xdg/cfg", AppName),
			wantDataDir:   filepath.Join("/xdg/data", AppName),
		},
		{
			name:          "linux default fallback",
			goos:          "linux",
			env:           map[string]string{},
			homeDir:       "/home/alice",
			userConfigDir: "/home/alice/.config",
			wantConfigDir: filepath.Join("/home/alice/.config", AppName),
			wantDataDir:   filepath.Join("/home/alice", ".local", "share", AppName),
		},
		{
			name:          "darwin default",
			goos:          "darwin",
			env:           map[string]string{},
			homeDir:       "/Users/alice",
			userConfigDir: "/Users/alice/Library/Application Support",
			wantConfigDir: filepath.Join("/Users/alice/Library/Application Support", AppName),
			wantDataDir:   filepath.Join("/Users/alice/Library/Application Support", AppName),
		},
		{
			name:          "windows appdata and localappdata",
			goos:          "windows",
			env:           map[string]string{"LOCALAPPDATA": "/localappdata"},
			homeDir:       "/users/alice",
			userConfigDir: "/roaming",
			wantConfigDir: filepath.Join("/roaming", AppName),
			wantDataDir:   filepath.Join("/localappdata", AppName),
		},
		{
			name:          "linux userConfigDir error falls back to home",
			goos:          "linux",
			env:           map[string]string{},
			homeDir:       "/home/bob",
			userConfigErr: errors.New("no config dir"),
			wantConfigDir: filepath.Join("/home/bob", ".config", AppName),
			wantDataDir:   filepath.Join("/home/bob", ".local", "share", AppName),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolvePaths(
				tt.goos,
				func(k string) string { return tt.env[k] },
				func() (string, error) { return tt.homeDir, nil },
				func() (string, error) { return tt.userConfigDir, tt.userConfigErr },
			)
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolvePaths() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got.ConfigDir != tt.wantConfigDir {
				t.Errorf("ConfigDir = %q, want %q", got.ConfigDir, tt.wantConfigDir)
			}
			if got.DataDir != tt.wantDataDir {
				t.Errorf("DataDir = %q, want %q", got.DataDir, tt.wantDataDir)
			}
		})
	}
}

func TestPaths_HelpersAndEnsureDirs(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	p := Paths{
		ConfigDir: filepath.Join(base, "cfg"),
		DataDir:   filepath.Join(base, "data"),
	}

	if err := p.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs() error = %v", err)
	}

	if runtime.GOOS != "windows" {
		for _, dir := range []string{p.ConfigDir, p.DataDir} {
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatalf("stat %q: %v", dir, err)
			}
			if perm := info.Mode().Perm(); perm != 0o700 {
				t.Errorf("dir %q perm = %o, want 0700", dir, perm)
			}
		}
	}

	cases := []struct {
		name string
		got  string
		want string
	}{
		{"lender config", p.LenderConfigPath(), filepath.Join(p.ConfigDir, "lender.json")},
		{"borrower config", p.BorrowerConfigPath(), filepath.Join(p.ConfigDir, "borrower.json")},
		{"peers", p.PeersPath(), filepath.Join(p.ConfigDir, "peers.json")},
		{"leases", p.LeasesPath(), filepath.Join(p.DataDir, "leases.json")},
		{"audit log", p.AuditLogPath(), filepath.Join(p.DataDir, "audit.jsonl")},
		{"cert", p.CertPath(), filepath.Join(p.DataDir, "cert.pem")},
		{"key", p.KeyPath(), filepath.Join(p.DataDir, "key.pem")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.got != tc.want {
				t.Errorf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}

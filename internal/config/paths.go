package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

const AppName = "agent-lend"

// Paths holds resolved OS/XDG configuration and data directories for agent-lend.
type Paths struct {
	ConfigDir string
	DataDir   string
}

// ResolvePaths determines the configuration and data directories for the current OS.
func ResolvePaths() (Paths, error) {
	return resolvePaths(runtime.GOOS, os.Getenv, os.UserHomeDir, os.UserConfigDir)
}

func resolvePaths(
	goos string,
	getenv func(string) string,
	userHomeDir func() (string, error),
	userConfigDir func() (string, error),
) (Paths, error) {
	configBase, err := resolveConfigBase(goos, getenv, userHomeDir, userConfigDir)
	if err != nil {
		return Paths{}, fmt.Errorf("resolve config dir: %w", err)
	}
	dataBase, err := resolveDataBase(goos, getenv, userHomeDir, userConfigDir)
	if err != nil {
		return Paths{}, fmt.Errorf("resolve data dir: %w", err)
	}
	return Paths{
		ConfigDir: filepath.Join(configBase, AppName),
		DataDir:   filepath.Join(dataBase, AppName),
	}, nil
}

func resolveConfigBase(
	goos string,
	getenv func(string) string,
	userHomeDir func() (string, error),
	userConfigDir func() (string, error),
) (string, error) {
	if goos != "windows" {
		if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
			return xdg, nil
		}
	}
	if dir, err := userConfigDir(); err == nil && dir != "" {
		return dir, nil
	}
	home, err := userHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config"), nil
}

func resolveDataBase(
	goos string,
	getenv func(string) string,
	userHomeDir func() (string, error),
	userConfigDir func() (string, error),
) (string, error) {
	switch goos {
	case "windows":
		if local := getenv("LOCALAPPDATA"); local != "" {
			return local, nil
		}
		return userConfigDir()
	case "darwin":
		if xdg := getenv("XDG_DATA_HOME"); xdg != "" {
			return xdg, nil
		}
		if dir, err := userConfigDir(); err == nil && dir != "" {
			return dir, nil
		}
		home, err := userHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support"), nil
	default:
		if xdg := getenv("XDG_DATA_HOME"); xdg != "" {
			return xdg, nil
		}
		home, err := userHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".local", "share"), nil
	}
}

// EnsureDirs creates ConfigDir and DataDir with 0700 permissions if missing.
func (p Paths) EnsureDirs() error {
	if err := os.MkdirAll(p.ConfigDir, DirPerm); err != nil {
		return fmt.Errorf("create config dir %q: %w", p.ConfigDir, err)
	}
	if err := os.MkdirAll(p.DataDir, DirPerm); err != nil {
		return fmt.Errorf("create data dir %q: %w", p.DataDir, err)
	}
	return nil
}

// LenderConfigPath returns the path to lender.json.
func (p Paths) LenderConfigPath() string {
	return filepath.Join(p.ConfigDir, "lender.json")
}

// BorrowerConfigPath returns the path to borrower.json.
func (p Paths) BorrowerConfigPath() string {
	return filepath.Join(p.ConfigDir, "borrower.json")
}

// PeersPath returns the path to peers.json.
func (p Paths) PeersPath() string {
	return filepath.Join(p.ConfigDir, "peers.json")
}

// PendingUnpairPath returns the path to pending_unpair.json: lenders removed
// here that have not been told yet. Like peers.json it holds bearer tokens.
func (p Paths) PendingUnpairPath() string {
	return filepath.Join(p.ConfigDir, "pending_unpair.json")
}

// LeasesPath returns the path to leases.json.
func (p Paths) LeasesPath() string {
	return filepath.Join(p.DataDir, "leases.json")
}

// BorrowedHistoryPath returns the path to borrowed_history.json.
func (p Paths) BorrowedHistoryPath() string {
	return filepath.Join(p.DataDir, "borrowed_history.json")
}

// AuditLogPath returns the path to audit.log.
func (p Paths) AuditLogPath() string {
	return filepath.Join(p.DataDir, "audit.log")
}

// CertPath returns the path to the TLS certificate PEM file.
func (p Paths) CertPath() string {
	return filepath.Join(p.DataDir, "cert.pem")
}

// KeyPath returns the path to the TLS private key PEM file.
func (p Paths) KeyPath() string {
	return filepath.Join(p.DataDir, "key.pem")
}

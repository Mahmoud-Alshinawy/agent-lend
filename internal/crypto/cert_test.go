package crypto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGenerateSelfSignedCert(t *testing.T) {
	t.Parallel()

	certPEM, keyPEM, tlsCert, err := GenerateSelfSignedCert("test-lender", 24*time.Hour)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert() error = %v", err)
	}
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		t.Fatal("expected non-empty PEM outputs")
	}
	if tlsCert.Leaf == nil {
		t.Fatal("expected tlsCert.Leaf to be populated")
	}
	pub, ok := tlsCert.Leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		t.Fatalf("public key type = %T, want *ecdsa.PublicKey", tlsCert.Leaf.PublicKey)
	}
	if pub.Curve != elliptic.P256() {
		t.Errorf("curve = %v, want P-256", pub.Curve)
	}
	pin := SPKIFingerprint(tlsCert.Leaf)
	if err := ValidateSPKIFingerprint(pin); err != nil {
		t.Fatalf("ValidateSPKIFingerprint(%q) error = %v", pin, err)
	}
}

func TestLoadOrGenerateCert(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")

	_, pin1, err := LoadOrGenerateCert(certPath, keyPath, "lender-a")
	if err != nil {
		t.Fatalf("first LoadOrGenerateCert() error = %v", err)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{certPath, keyPath} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %q: %v", p, err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Errorf("%q perm = %o, want 0600", p, perm)
			}
		}
	}

	_, pin2, err := LoadOrGenerateCert(certPath, keyPath, "lender-a")
	if err != nil {
		t.Fatalf("second LoadOrGenerateCert() error = %v", err)
	}
	if pin1 != pin2 {
		t.Errorf("reloaded SPKI pin %q != original %q", pin2, pin1)
	}
}

func TestValidateAndEqualSPKIFingerprint(t *testing.T) {
	t.Parallel()

	validLower := SPKIPrefix + strings.Repeat("ab", 32)
	validUpper := SPKIPrefix + strings.Repeat("AB", 32)

	tests := []struct {
		name    string
		pin     string
		wantErr bool
	}{
		{name: "valid lowercase", pin: validLower, wantErr: false},
		{name: "valid uppercase", pin: validUpper, wantErr: false},
		{name: "empty", pin: "", wantErr: true},
		{name: "missing prefix", pin: strings.Repeat("ab", 32), wantErr: true},
		{name: "wrong length", pin: SPKIPrefix + "abcd", wantErr: true},
		{name: "non-hex", pin: SPKIPrefix + strings.Repeat("zz", 32), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateSPKIFingerprint(tt.pin)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateSPKIFingerprint(%q) error = %v, wantErr %v", tt.pin, err, tt.wantErr)
			}
		})
	}

	if !EqualSPKIFingerprint(validLower, validUpper) {
		t.Error("EqualSPKIFingerprint() should match case-insensitively on valid hex")
	}
	if EqualSPKIFingerprint(validLower, SPKIPrefix+strings.Repeat("cd", 32)) {
		t.Error("EqualSPKIFingerprint() matched different fingerprints")
	}
	if EqualSPKIFingerprint("", "") {
		t.Error("EqualSPKIFingerprint() matched empty strings")
	}
}

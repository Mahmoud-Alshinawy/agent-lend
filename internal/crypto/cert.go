package crypto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	SPKIPrefix          = "sha256:"
	DefaultCertValidity = 10 * 365 * 24 * time.Hour
	certClockSkewGrace  = 5 * time.Minute
)

var (
	ErrInvalidSPKIPin    = errors.New("invalid SPKI fingerprint")
	ErrSPKIMismatch      = errors.New("peer SPKI fingerprint mismatch")
	ErrNoPeerCertificate = errors.New("peer presented no certificate")
)

// GenerateSelfSignedCert creates an ECDSA P-256 self-signed certificate and PKCS#8 private key.
func GenerateSelfSignedCert(commonName string, validity time.Duration) (certPEM, keyPEM []byte, tlsCert tls.Certificate, err error) {
	if commonName == "" {
		commonName = "agent-lend"
	}
	if validity <= 0 {
		validity = DefaultCertValidity
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, tls.Certificate{}, fmt.Errorf("generate P-256 key: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, tls.Certificate{}, fmt.Errorf("generate cert serial: %w", err)
	}

	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: commonName,
		},
		NotBefore:             now.Add(-certClockSkewGrace),
		NotAfter:              now.Add(validity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, tls.Certificate{}, fmt.Errorf("create certificate: %w", err)
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, tls.Certificate{}, fmt.Errorf("marshal private key: %w", err)
	}

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	tlsCert, err = tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, tls.Certificate{}, fmt.Errorf("load generated key pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, tls.Certificate{}, fmt.Errorf("parse generated certificate: %w", err)
	}
	tlsCert.Leaf = leaf

	return certPEM, keyPEM, tlsCert, nil
}

// LoadOrGenerateCert loads an existing cert/key PEM pair or generates and persists a new one (0600).
func LoadOrGenerateCert(certPath, keyPath, commonName string) (tls.Certificate, string, error) {
	if cert, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		pin, err := SPKIFingerprintFromTLSCert(cert)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		return cert, pin, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return tls.Certificate{}, "", fmt.Errorf("load existing key pair: %w", err)
	}

	certPEM, keyPEM, cert, err := GenerateSelfSignedCert(commonName, DefaultCertValidity)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if err := writeFile0600(keyPath, keyPEM); err != nil {
		return tls.Certificate{}, "", fmt.Errorf("write key file: %w", err)
	}
	if err := writeFile0600(certPath, certPEM); err != nil {
		return tls.Certificate{}, "", fmt.Errorf("write cert file: %w", err)
	}
	return cert, SPKIFingerprint(cert.Leaf), nil
}

// SPKIFingerprint computes the canonical "sha256:<lowercase-hex>" digest of cert.RawSubjectPublicKeyInfo.
func SPKIFingerprint(cert *x509.Certificate) string {
	if cert == nil {
		return ""
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return SPKIPrefix + hex.EncodeToString(sum[:])
}

// SPKIFingerprintFromTLSCert extracts the leaf certificate and computes its SPKI fingerprint.
func SPKIFingerprintFromTLSCert(cert tls.Certificate) (string, error) {
	if cert.Leaf != nil {
		return SPKIFingerprint(cert.Leaf), nil
	}
	if len(cert.Certificate) == 0 {
		return "", ErrNoPeerCertificate
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return "", fmt.Errorf("parse leaf certificate: %w", err)
	}
	return SPKIFingerprint(leaf), nil
}

// NormalizeSPKIFingerprint validates and canonicalizes a "sha256:<64-hex>" SPKI pin.
func NormalizeSPKIFingerprint(pin string) (string, error) {
	if !strings.HasPrefix(pin, SPKIPrefix) {
		return "", fmt.Errorf("%w: must start with %q", ErrInvalidSPKIPin, SPKIPrefix)
	}
	hexPart := strings.ToLower(strings.TrimPrefix(pin, SPKIPrefix))
	if len(hexPart) != sha256.Size*2 {
		return "", fmt.Errorf("%w: expected %d hex chars, got %d", ErrInvalidSPKIPin, sha256.Size*2, len(hexPart))
	}
	if _, err := hex.DecodeString(hexPart); err != nil {
		return "", fmt.Errorf("%w: invalid hex", ErrInvalidSPKIPin)
	}
	return SPKIPrefix + hexPart, nil
}

// ValidateSPKIFingerprint verifies that pin is a well-formed SPKI SHA-256 fingerprint.
func ValidateSPKIFingerprint(pin string) error {
	_, err := NormalizeSPKIFingerprint(pin)
	return err
}

// EqualSPKIFingerprint compares two SPKI pins in constant time after canonical validation.
func EqualSPKIFingerprint(a, b string) bool {
	na, err := NormalizeSPKIFingerprint(a)
	if err != nil {
		return false
	}
	nb, err := NormalizeSPKIFingerprint(b)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(na), []byte(nb)) == 1
}

func writeFile0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

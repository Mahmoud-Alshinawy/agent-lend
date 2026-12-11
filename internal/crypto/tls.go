package crypto

import (
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"fmt"
)

const ALPNProtocol = "agent-lend/1"

// ServerTLSOption configures optional server TLS settings.
type ServerTLSOption func(*tls.Config)

// WithClientSPKIVerifier enables requesting and verifying a client certificate SPKI fingerprint.
func WithClientSPKIVerifier(fn func(spki string) error) ServerTLSOption {
	return func(cfg *tls.Config) {
		if fn == nil {
			return
		}
		cfg.ClientAuth = tls.RequireAnyClientCert
		cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			spki, err := spkiFromRawCerts(rawCerts)
			if err != nil {
				return err
			}
			return fn(spki)
		}
	}
}

// NewServerTLSConfig builds a TLS 1.3-only server configuration using cert.
func NewServerTLSConfig(cert tls.Certificate, opts ...ServerTLSOption) *tls.Config {
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{ALPNProtocol},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	return cfg
}

// ClientTLSOption configures optional client TLS settings.
type ClientTLSOption func(*tls.Config)

// WithClientCertificate attaches a client TLS certificate for optional mTLS.
func WithClientCertificate(cert tls.Certificate) ClientTLSOption {
	return func(cfg *tls.Config) {
		cfg.Certificates = []tls.Certificate{cert}
	}
}

// NewClientTLSConfig builds a TLS 1.3-only client config pinned to expectedSPKI.
// Fails closed if expectedSPKI is empty or malformed.
func NewClientTLSConfig(expectedSPKI string, opts ...ClientTLSOption) (*tls.Config, error) {
	canonicalPin, err := NormalizeSPKIFingerprint(expectedSPKI)
	if err != nil {
		return nil, err
	}
	expectedBytes := []byte(canonicalPin)

	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		NextProtos: []string{ALPNProtocol},
		// Self-signed certs bypass CA verification; security is enforced by SPKI pinning below.
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			gotSPKI, err := spkiFromRawCerts(rawCerts)
			if err != nil {
				return err
			}
			if subtle.ConstantTimeCompare([]byte(gotSPKI), expectedBytes) != 1 {
				return fmt.Errorf("%w: got %s", ErrSPKIMismatch, gotSPKI)
			}
			return nil
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	return cfg, nil
}

func spkiFromRawCerts(rawCerts [][]byte) (string, error) {
	if len(rawCerts) == 0 {
		return "", ErrNoPeerCertificate
	}
	leaf, err := x509.ParseCertificate(rawCerts[0])
	if err != nil {
		return "", fmt.Errorf("parse peer certificate: %w", err)
	}
	return SPKIFingerprint(leaf), nil
}

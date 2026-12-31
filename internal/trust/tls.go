package trust

import (
	"crypto/subtle"
	"crypto/tls"
	"fmt"
)

const ALPNProtocol = "agent-lend/1"

// ServerTLSOption configures optional server TLS settings.
type ServerTLSOption func(*tls.Config)

// WithClientSPKIVerifier enables requesting and verifying a client certificate SPKI fingerprint.
// Uses VerifyConnection so verification runs on every handshake (including resumptions).
func WithClientSPKIVerifier(fn func(spki string) error) ServerTLSOption {
	return func(cfg *tls.Config) {
		if fn == nil {
			return
		}
		cfg.ClientAuth = tls.RequireAnyClientCert
		cfg.SessionTicketsDisabled = true
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			spki, err := spkiFromConnectionState(cs)
			if err != nil {
				return err
			}
			return fn(spki)
		}
	}
}

// NewServerTLSConfig builds a TLS 1.3-only server configuration using cert. It
// asks clients for a certificate but does not require one: older versions send
// none. See ClientSPKI.
func NewServerTLSConfig(cert tls.Certificate, opts ...ServerTLSOption) *tls.Config {
	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{ALPNProtocol},
		ClientAuth:             tls.RequestClientCert,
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
		VerifyConnection: func(cs tls.ConnectionState) error {
			gotSPKI, err := spkiFromConnectionState(cs)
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

// ClientSPKI returns the fingerprint of the key a client proved to hold in the
// TLS handshake, or "" if it showed no certificate.
func ClientSPKI(cs tls.ConnectionState) string {
	spki, err := spkiFromConnectionState(cs)
	if err != nil {
		return ""
	}
	return spki
}

func spkiFromConnectionState(cs tls.ConnectionState) (string, error) {
	if len(cs.PeerCertificates) == 0 {
		return "", ErrNoPeerCertificate
	}
	return SPKIFingerprint(cs.PeerCertificates[0]), nil
}

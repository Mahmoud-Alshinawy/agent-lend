package crypto

import (
	"crypto/tls"
	"errors"
	"net"
	"testing"
	"time"
)

func TestNewClientTLSConfig_FailClosedOnInvalidSPKI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pin  string
	}{
		{name: "empty pin", pin: ""},
		{name: "malformed prefix", pin: "md5:deadbeef"},
		{name: "short hex", pin: "sha256:1234"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := NewClientTLSConfig(tt.pin)
			if !errors.Is(err, ErrInvalidSPKIPin) {
				t.Fatalf("NewClientTLSConfig(%q) error = %v, want ErrInvalidSPKIPin", tt.pin, err)
			}
			if cfg != nil {
				t.Fatalf("expected nil config on error")
			}
		})
	}
}

func TestTLS13HandshakeAndSPKIPinning(t *testing.T) {
	t.Parallel()

	_, _, serverCert, err := GenerateSelfSignedCert("lender", time.Hour)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert(server) error = %v", err)
	}
	serverPin := SPKIFingerprint(serverCert.Leaf)

	_, _, otherCert, err := GenerateSelfSignedCert("other", time.Hour)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert(other) error = %v", err)
	}
	wrongPin := SPKIFingerprint(otherCert.Leaf)

	tests := []struct {
		name      string
		clientPin string
		wantErr   error
	}{
		{name: "matching SPKI succeeds", clientPin: serverPin, wantErr: nil},
		{name: "mismatched SPKI fails", clientPin: wrongPin, wantErr: ErrSPKIMismatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			serverCfg := NewServerTLSConfig(serverCert)
			clientCfg, err := NewClientTLSConfig(tt.clientPin)
			if err != nil {
				t.Fatalf("NewClientTLSConfig() error = %v", err)
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("net.Listen() error = %v", err)
			}
			defer ln.Close()

			serverErrCh := make(chan error, 1)
			go func() {
				sConn, err := ln.Accept()
				if err != nil {
					serverErrCh <- err
					return
				}
				defer sConn.Close()
				_ = sConn.SetDeadline(time.Now().Add(5 * time.Second))
				tlsServer := tls.Server(sConn, serverCfg)
				serverErrCh <- tlsServer.Handshake()
			}()

			cConn, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatalf("net.DialTimeout() error = %v", err)
			}
			defer cConn.Close()
			_ = cConn.SetDeadline(time.Now().Add(5 * time.Second))

			tlsClient := tls.Client(cConn, clientCfg)
			clientErr := tlsClient.Handshake()

			if tt.wantErr != nil {
				if !errors.Is(clientErr, tt.wantErr) {
					t.Fatalf("client Handshake() error = %v, want %v", clientErr, tt.wantErr)
				}
				_ = cConn.Close()
				<-serverErrCh
				return
			}

			if clientErr != nil {
				t.Fatalf("client Handshake() unexpected error = %v", clientErr)
			}
			if err := <-serverErrCh; err != nil {
				t.Fatalf("server Handshake() unexpected error = %v", err)
			}

			state := tlsClient.ConnectionState()
			if state.Version != tls.VersionTLS13 {
				t.Errorf("TLS version = %x, want TLS 1.3 (%x)", state.Version, tls.VersionTLS13)
			}
			if state.NegotiatedProtocol != ALPNProtocol {
				t.Errorf("ALPN = %q, want %q", state.NegotiatedProtocol, ALPNProtocol)
			}
		})
	}
}

func TestVerifyPeerCertificate_RejectsEmptyCerts(t *testing.T) {
	t.Parallel()

	_, _, cert, err := GenerateSelfSignedCert("lender", time.Hour)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert() error = %v", err)
	}
	cfg, err := NewClientTLSConfig(SPKIFingerprint(cert.Leaf))
	if err != nil {
		t.Fatalf("NewClientTLSConfig() error = %v", err)
	}
	if err := cfg.VerifyConnection(tls.ConnectionState{}); !errors.Is(err, ErrNoPeerCertificate) {
		t.Errorf("VerifyConnection(empty) = %v, want ErrNoPeerCertificate", err)
	}
	srvCfg := NewServerTLSConfig(cert)
	if !srvCfg.SessionTicketsDisabled {
		t.Errorf("expected SessionTicketsDisabled = true on server TLS config")
	}
}

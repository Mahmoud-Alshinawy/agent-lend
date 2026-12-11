package protocol

import (
	"io"
	"net"
	"testing"
	"time"
)

func TestDefaultYamuxConfig(t *testing.T) {
	t.Parallel()

	cfg := DefaultYamuxConfig()
	if !cfg.EnableKeepAlive {
		t.Error("EnableKeepAlive = false, want true")
	}
	if cfg.KeepAliveInterval != 15*time.Second {
		t.Errorf("KeepAliveInterval = %v, want 15s", cfg.KeepAliveInterval)
	}
	if cfg.ConnectionWriteTimeout != 30*time.Second {
		t.Errorf("ConnectionWriteTimeout = %v, want 30s", cfg.ConnectionWriteTimeout)
	}
	if cfg.StreamOpenTimeout != 30*time.Second {
		t.Errorf("StreamOpenTimeout = %v, want 30s", cfg.StreamOpenTimeout)
	}
	if cfg.StreamCloseTimeout != 30*time.Second {
		t.Errorf("StreamCloseTimeout = %v, want 30s", cfg.StreamCloseTimeout)
	}
}

func TestYamuxSessions_MultiplexTypedStreams(t *testing.T) {
	t.Parallel()

	cConn, sConn := net.Pipe()
	clientSess, err := NewClientSession(cConn, nil)
	if err != nil {
		t.Fatalf("NewClientSession() error = %v", err)
	}
	defer clientSess.Close()

	serverSess, err := NewServerSession(sConn, nil)
	if err != nil {
		t.Fatalf("NewServerSession() error = %v", err)
	}
	defer serverSess.Close()

	done := make(chan error, 1)
	go func() {
		stream, hdr, err := AcceptTypedStream(serverSess)
		if err != nil {
			done <- err
			return
		}
		defer stream.Close()
		if hdr.Type != StreamChat || hdr.SessionID != "sess-42" {
			done <- io.ErrUnexpectedEOF
			return
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(stream, buf); err != nil {
			done <- err
			return
		}
		_, err = stream.Write(buf)
		done <- err
	}()

	stream, err := OpenTypedStream(clientSess, StreamHeader{
		Type:      StreamChat,
		SessionID: "sess-42",
	})
	if err != nil {
		t.Fatalf("OpenTypedStream() error = %v", err)
	}
	defer stream.Close()

	if _, err := stream.Write([]byte("ping")); err != nil {
		t.Fatalf("stream.Write() error = %v", err)
	}
	resp := make([]byte, 4)
	if _, err := io.ReadFull(stream, resp); err != nil {
		t.Fatalf("io.ReadFull() error = %v", err)
	}
	if string(resp) != "ping" {
		t.Errorf("echo = %q, want %q", resp, "ping")
	}
	if err := <-done; err != nil {
		t.Fatalf("server stream error = %v", err)
	}
}

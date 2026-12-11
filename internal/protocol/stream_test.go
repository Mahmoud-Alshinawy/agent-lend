package protocol

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestWriteAndReadStreamHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  StreamHeader
	}{
		{name: "control stream empty session", hdr: StreamHeader{Type: StreamControl}},
		{name: "chat stream with session id", hdr: StreamHeader{Type: StreamChat, SessionID: "sess-abc-123"}},
		{name: "mcp stream with session id", hdr: StreamHeader{Type: StreamMCP, SessionID: "sess-xyz"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			if err := WriteStreamHeader(&buf, tt.hdr); err != nil {
				t.Fatalf("WriteStreamHeader() error = %v", err)
			}
			got, err := ReadStreamHeader(&buf)
			if err != nil {
				t.Fatalf("ReadStreamHeader() error = %v", err)
			}
			if got.Version != ProtocolVersion {
				t.Errorf("Version = %d, want %d", got.Version, ProtocolVersion)
			}
			if got.Type != tt.hdr.Type {
				t.Errorf("Type = %v, want %v", got.Type, tt.hdr.Type)
			}
			if got.SessionID != tt.hdr.SessionID {
				t.Errorf("SessionID = %q, want %q", got.SessionID, tt.hdr.SessionID)
			}
		})
	}
}

func TestReadStreamHeader_RejectsInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     []byte
		wantErr error
	}{
		{name: "bad magic", raw: []byte{'X', 'Y', 1, 1, 0, 0}, wantErr: ErrInvalidStreamHeader},
		{name: "unsupported version", raw: []byte{'A', 'L', 99, 1, 0, 0}, wantErr: ErrUnsupportedVersion},
		{name: "unknown stream type", raw: []byte{'A', 'L', 1, 42, 0, 0}, wantErr: ErrUnknownStreamType},
		{name: "oversized session id", raw: []byte{'A', 'L', 1, 4, 0x02, 0x00}, wantErr: ErrInvalidStreamHeader},
		// Older borrowers open the retired PTY stream (type 2).
		{name: "retired pty stream", raw: []byte{'A', 'L', 1, 2, 0, 0}, wantErr: ErrUnknownStreamType},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ReadStreamHeader(bytes.NewReader(tt.raw))
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("ReadStreamHeader() error = %v, want %v", err, tt.wantErr)
			}
		})
	}

	var buf bytes.Buffer
	err := WriteStreamHeader(&buf, StreamHeader{
		Type:      StreamChat,
		SessionID: strings.Repeat("a", MaxSessionIDLen+1),
	})
	if !errors.Is(err, ErrInvalidStreamHeader) {
		t.Errorf("WriteStreamHeader(too long) error = %v, want ErrInvalidStreamHeader", err)
	}
}

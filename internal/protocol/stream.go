package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/hashicorp/yamux"
)

const streamHeaderReadTimeout = 10 * time.Second

const (
	ProtocolVersion uint8 = 1
	MaxSessionIDLen       = 256
	streamHeaderLen       = 6
)

var streamMagic = [2]byte{'A', 'L'}

var (
	ErrInvalidStreamHeader = errors.New("invalid stream header")
	ErrUnsupportedVersion  = errors.New("unsupported protocol version")
	ErrUnknownStreamType   = errors.New("unknown stream type")
)

// StreamType identifies the purpose of a Yamux stream.
type StreamType uint8

const (
	StreamControl StreamType = 1
	// 2 was the raw PTY stream. Borrowers never get Claude's TUI any more, so
	// the value is retired and an old client opening it fails clearly.

	// StreamMCP and StreamChat carried chat mode, which was removed. Only older
	// borrowers still open them, and the lender refuses.
	StreamMCP  StreamType = 3
	StreamChat StreamType = 4
	// StreamAPI carries one HTTP/1.1 request of a lease and its
	// response. The header's session ID is the lease ID.
	StreamAPI StreamType = 5
)

// Valid reports whether t is a recognized stream type.
func (t StreamType) Valid() bool {
	return t == StreamControl || t == StreamMCP || t == StreamChat || t == StreamAPI
}

// String returns a human-readable name for the stream type.
func (t StreamType) String() string {
	switch t {
	case StreamControl:
		return "control"
	case StreamChat:
		return "chat"
	case StreamMCP:
		return "mcp"
	case StreamAPI:
		return "api"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(t))
	}
}

// StreamHeader is written as the first bytes of every Yamux stream:
// [2B magic "AL"][1B version][1B stream type][2B big-endian sessionID len][sessionID UTF-8].
type StreamHeader struct {
	Version   uint8
	Type      StreamType
	SessionID string
}

// WriteStreamHeader encodes and writes h to w.
func WriteStreamHeader(w io.Writer, h StreamHeader) error {
	if h.Version == 0 {
		h.Version = ProtocolVersion
	}
	if !h.Type.Valid() {
		return fmt.Errorf("%w: %d", ErrUnknownStreamType, h.Type)
	}
	if len(h.SessionID) > MaxSessionIDLen {
		return fmt.Errorf("%w: session id length %d exceeds max %d", ErrInvalidStreamHeader, len(h.SessionID), MaxSessionIDLen)
	}

	buf := make([]byte, streamHeaderLen+len(h.SessionID))
	buf[0] = streamMagic[0]
	buf[1] = streamMagic[1]
	buf[2] = h.Version
	buf[3] = uint8(h.Type)
	binary.BigEndian.PutUint16(buf[4:6], uint16(len(h.SessionID)))
	copy(buf[6:], h.SessionID)

	if _, err := w.Write(buf); err != nil {
		return fmt.Errorf("write stream header: %w", err)
	}
	return nil
}

// ReadStreamHeader reads and validates a StreamHeader from r.
func ReadStreamHeader(r io.Reader) (StreamHeader, error) {
	var fixed [streamHeaderLen]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return StreamHeader{}, fmt.Errorf("read stream header: %w", err)
	}
	if fixed[0] != streamMagic[0] || fixed[1] != streamMagic[1] {
		return StreamHeader{}, fmt.Errorf("%w: bad magic %q", ErrInvalidStreamHeader, fixed[:2])
	}
	version := fixed[2]
	if version != ProtocolVersion {
		return StreamHeader{}, fmt.Errorf("%w: got %d, want %d", ErrUnsupportedVersion, version, ProtocolVersion)
	}
	st := StreamType(fixed[3])
	if !st.Valid() {
		return StreamHeader{}, fmt.Errorf("%w: %d", ErrUnknownStreamType, st)
	}
	idLen := int(binary.BigEndian.Uint16(fixed[4:6]))
	if idLen > MaxSessionIDLen {
		return StreamHeader{}, fmt.Errorf("%w: session id length %d exceeds max %d", ErrInvalidStreamHeader, idLen, MaxSessionIDLen)
	}

	var sessionID string
	if idLen > 0 {
		idBytes := make([]byte, idLen)
		if _, err := io.ReadFull(r, idBytes); err != nil {
			return StreamHeader{}, fmt.Errorf("read stream session id: %w", err)
		}
		sessionID = string(idBytes)
	}

	return StreamHeader{
		Version:   version,
		Type:      st,
		SessionID: sessionID,
	}, nil
}

// OpenTypedStream opens a Yamux stream and writes its StreamHeader.
func OpenTypedStream(sess *yamux.Session, h StreamHeader) (*yamux.Stream, error) {
	stream, err := sess.OpenStream()
	if err != nil {
		return nil, err
	}
	if err := WriteStreamHeader(stream, h); err != nil {
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}

// AcceptTypedStream accepts a Yamux stream and reads its StreamHeader with a
// bounded read deadline so a stalled peer cannot wedge the accept loop.
func AcceptTypedStream(sess *yamux.Session) (*yamux.Stream, StreamHeader, error) {
	stream, err := sess.AcceptStream()
	if err != nil {
		return nil, StreamHeader{}, err
	}
	hdr, err := ReadTypedStream(stream)
	if err != nil {
		return nil, StreamHeader{}, err
	}
	return stream, hdr, nil
}

// ReadTypedStream reads the StreamHeader of an accepted stream with a bounded
// read deadline. It closes the stream if there is no valid header.
func ReadTypedStream(stream *yamux.Stream) (StreamHeader, error) {
	_ = stream.SetReadDeadline(time.Now().Add(streamHeaderReadTimeout))
	hdr, err := ReadStreamHeader(stream)
	if err != nil {
		_ = stream.Close()
		return StreamHeader{}, err
	}
	_ = stream.SetReadDeadline(time.Time{})
	return hdr, nil
}

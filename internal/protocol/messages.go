package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const MaxControlFrameBytes = 1 << 20 // 1 MiB

var (
	ErrFrameTooLarge = errors.New("control frame exceeds maximum size")
	ErrEmptyFrame    = errors.New("empty control frame")
)

// MessageType discriminates typed payloads on the Control JSON stream.
type MessageType string

const (
	MsgPairRequest    MessageType = "pair.request"
	MsgPairResponse   MessageType = "pair.response"
	MsgAuthRequest    MessageType = "auth.request"
	MsgAuthResponse   MessageType = "auth.response"
	MsgLeaseRequest   MessageType = "lease.request"
	MsgLeaseApproval  MessageType = "lease.approval"
	MsgLeaseStatus    MessageType = "lease.status"
	MsgLeasePause     MessageType = "lease.pause"
	MsgLeaseRevoke    MessageType = "lease.revoke"
	MsgLeaseRelease   MessageType = "lease.release"
	MsgSessionOpen    MessageType = "session.open"
	MsgSessionOpenAck MessageType = "session.open.ack"
	MsgSessionResize  MessageType = "session.resize"
	MsgSessionClose   MessageType = "session.close"
	MsgHeartbeat      MessageType = "heartbeat"
	MsgHeartbeatAck   MessageType = "heartbeat.ack"
	MsgError          MessageType = "error"
)

// LeaseState describes the lifecycle state of a lease.
type LeaseState string

const (
	LeasePending  LeaseState = "pending"
	LeaseActive   LeaseState = "active"
	LeasePaused   LeaseState = "paused"
	LeaseRevoked  LeaseState = "revoked"
	LeaseReleased LeaseState = "released"
	LeaseExpired  LeaseState = "expired"
)

// Envelope wraps every control message sent over StreamControl.
type Envelope struct {
	Type      MessageType     `json:"type"`
	ID        string          `json:"id,omitempty"`
	Timestamp time.Time       `json:"ts"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// EndpointInfo carries a peer's reachable LAN and Tailscale host:port addresses.
type EndpointInfo struct {
	LAN       string `json:"lan,omitempty"`
	Tailscale string `json:"tailscale,omitempty"`
}

// PairRequest is sent by a borrower redeeming a single-use pairing code.
type PairRequest struct {
	Code      string       `json:"code"`
	PeerName  string       `json:"peer_name"`
	PeerSPKI  string       `json:"peer_spki,omitempty"`
	Endpoints EndpointInfo `json:"endpoints,omitempty"`
}

// PairResponse returns pairing acceptance and the newly minted 256-bit bearer token.
type PairResponse struct {
	Accepted  bool         `json:"accepted"`
	Reason    string       `json:"reason,omitempty"`
	PeerID    string       `json:"peer_id,omitempty"`
	PeerName  string       `json:"peer_name,omitempty"`
	Token     string       `json:"token,omitempty"`
	Endpoints EndpointInfo `json:"endpoints,omitempty"`
}

// AuthRequest authenticates a previously paired borrower over a new TLS session.
type AuthRequest struct {
	PeerID string `json:"peer_id"`
	Token  string `json:"token"`
}

// AuthResponse reports the result of AuthRequest.
type AuthResponse struct {
	Authenticated bool   `json:"authenticated"`
	Reason        string `json:"reason,omitempty"`
	LenderName    string `json:"lender_name,omitempty"`
}

// LeaseRequest requests a quota lease from the lender.
type LeaseRequest struct {
	RequestID      string  `json:"request_id"`
	Agent          string  `json:"agent,omitempty"`
	WeeklyPct      float64 `json:"weekly_pct,omitempty"`
	FiveHourPct    float64 `json:"five_hour_pct,omitempty"`
	MaxUSD         float64 `json:"max_usd,omitempty"`
	MaxHours       float64 `json:"max_hours,omitempty"`
	AllowRollover  bool    `json:"allow_rollover,omitempty"`
	Private        bool    `json:"private,omitempty"`
	Reason         string  `json:"reason,omitempty"`
	RequestedModel string  `json:"requested_model,omitempty"`
	WorkdirHint    string  `json:"workdir_hint,omitempty"`
}

// LeaseApproval carries the lender's approval or denial of a LeaseRequest.
type LeaseApproval struct {
	RequestID              string     `json:"request_id"`
	LeaseID                string     `json:"lease_id,omitempty"`
	Approved               bool       `json:"approved"`
	Reason                 string     `json:"reason,omitempty"`
	GrantedDurationSeconds int64      `json:"granted_duration_seconds,omitempty"`
	ExpiresAt              *time.Time `json:"expires_at,omitempty"`
	ResetsAt               *time.Time `json:"resets_at,omitempty"`
	AllowedModels          []string   `json:"allowed_models,omitempty"`
}

// LeaseStatus reports current lease state and quota utilization.
type LeaseStatus struct {
	LeaseID             string     `json:"lease_id"`
	State               LeaseState `json:"state"`
	ExpiresAt           *time.Time `json:"expires_at,omitempty"`
	ResetsAt            *time.Time `json:"resets_at,omitempty"`
	RemainingSeconds    int64      `json:"remaining_seconds,omitempty"`
	ActiveSessions      int        `json:"active_sessions,omitempty"`
	Reason              string     `json:"reason,omitempty"`
	UsedWeeklyPct       float64    `json:"used_weekly_pct,omitempty"`
	FiveHourUtilization float64    `json:"five_hour_utilization,omitempty"`
	ReservePct          int        `json:"reserve_pct,omitempty"`
}

// LeasePause pauses or resumes an active lease (e.g., when lender reserve is hit).
type LeasePause struct {
	LeaseID             string     `json:"lease_id"`
	Paused              bool       `json:"paused"`
	ResetsAt            *time.Time `json:"resets_at,omitempty"`
	Reason              string     `json:"reason,omitempty"`
	UsedWeeklyPct       float64    `json:"used_weekly_pct,omitempty"`
	FiveHourUtilization float64    `json:"five_hour_utilization,omitempty"`
	ReservePct          int        `json:"reserve_pct,omitempty"`
}

// LeaseRevoke permanently revokes a lease from the lender side.
type LeaseRevoke struct {
	LeaseID             string     `json:"lease_id"`
	ResetsAt            *time.Time `json:"resets_at,omitempty"`
	Reason              string     `json:"reason,omitempty"`
	UsedWeeklyPct       float64    `json:"used_weekly_pct,omitempty"`
	FiveHourUtilization float64    `json:"five_hour_utilization,omitempty"`
	ReservePct          int        `json:"reserve_pct,omitempty"`
}

// LeaseRelease voluntarily ends a lease from the borrower side.
type LeaseRelease struct {
	LeaseID string `json:"lease_id"`
	Reason  string `json:"reason,omitempty"`
}

// SessionOpen requests spawning a remote Claude session bound to a lease.
type SessionOpen struct {
	LeaseID             string `json:"lease_id"`
	SessionID           string `json:"session_id"`
	Workdir             string `json:"workdir,omitempty"`
	Term                string `json:"term,omitempty"`
	ColorTerm           string `json:"color_term,omitempty"`
	Cols                uint16 `json:"cols"`
	Rows                uint16 `json:"rows"`
	SystemPromptContext string `json:"system_prompt_context,omitempty"`
	ExecPrompt          string `json:"exec_prompt,omitempty"`
	Model               string `json:"model,omitempty"`
}

// SessionOpenAck acknowledges a SessionOpen request.
type SessionOpenAck struct {
	SessionID string `json:"session_id"`
	Accepted  bool   `json:"accepted"`
	Reason    string `json:"reason,omitempty"`
}

// SessionResize updates the remote PTY window size.
type SessionResize struct {
	SessionID string `json:"session_id"`
	Cols      uint16 `json:"cols"`
	Rows      uint16 `json:"rows"`
}

// SessionClose signals that a session has ended or should be closed.
type SessionClose struct {
	SessionID string `json:"session_id"`
	ExitCode  int    `json:"exit_code,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// Heartbeat probes liveness over the control stream.
type Heartbeat struct {
	Seq    uint64    `json:"seq"`
	SentAt time.Time `json:"sent_at"`
}

// HeartbeatAck replies to a Heartbeat.
type HeartbeatAck struct {
	Seq        uint64    `json:"seq"`
	SentAt     time.Time `json:"sent_at"`
	ReceivedAt time.Time `json:"received_at"`
}

// ErrorMessage reports a protocol-level error on the control stream.
type ErrorMessage struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	RefID   string `json:"ref_id,omitempty"`
}

// NewEnvelope marshals payload into a timestamped Envelope.
func NewEnvelope(msgType MessageType, id string, payload any) (Envelope, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return Envelope{}, fmt.Errorf("marshal %s payload: %w", msgType, err)
		}
		raw = b
	}
	return Envelope{
		Type:      msgType,
		ID:        id,
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	}, nil
}

// DecodePayload unmarshals env.Payload into T.
func DecodePayload[T any](env Envelope) (T, error) {
	var out T
	if len(env.Payload) == 0 {
		return out, fmt.Errorf("envelope %s has empty payload", env.Type)
	}
	if err := json.Unmarshal(env.Payload, &out); err != nil {
		return out, fmt.Errorf("unmarshal %s payload: %w", env.Type, err)
	}
	return out, nil
}

// ControlCodec reads and writes 4-byte big-endian length-prefixed JSON Envelopes.
// Reads and writes are independently serialized so concurrent callers are safe.
type ControlCodec struct {
	rw  io.ReadWriter
	rmu sync.Mutex
	wmu sync.Mutex
}

// NewControlCodec wraps rw with a length-prefixed JSON control codec.
func NewControlCodec(rw io.ReadWriter) *ControlCodec {
	return &ControlCodec{rw: rw}
}

// WriteEnvelope frames and writes env to the underlying writer.
func (c *ControlCodec) WriteEnvelope(env Envelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal control envelope: %w", err)
	}
	if len(data) == 0 {
		return ErrEmptyFrame
	}
	if len(data) > MaxControlFrameBytes {
		return fmt.Errorf("%w: %d bytes (max %d)", ErrFrameTooLarge, len(data), MaxControlFrameBytes)
	}

	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))

	c.wmu.Lock()
	defer c.wmu.Unlock()

	if _, err := c.rw.Write(lenBuf[:]); err != nil {
		return fmt.Errorf("write control frame length: %w", err)
	}
	if _, err := c.rw.Write(data); err != nil {
		return fmt.Errorf("write control frame payload: %w", err)
	}
	return nil
}

// WriteMessage wraps payload in an Envelope and writes it.
func (c *ControlCodec) WriteMessage(msgType MessageType, id string, payload any) error {
	env, err := NewEnvelope(msgType, id, payload)
	if err != nil {
		return err
	}
	return c.WriteEnvelope(env)
}

// ReadEnvelope reads and decodes the next framed Envelope.
func (c *ControlCodec) ReadEnvelope() (Envelope, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()

	var lenBuf [4]byte
	if _, err := io.ReadFull(c.rw, lenBuf[:]); err != nil {
		return Envelope{}, err
	}
	frameLen := binary.BigEndian.Uint32(lenBuf[:])
	if frameLen == 0 {
		return Envelope{}, ErrEmptyFrame
	}
	if frameLen > MaxControlFrameBytes {
		return Envelope{}, fmt.Errorf("%w: %d bytes (max %d)", ErrFrameTooLarge, frameLen, MaxControlFrameBytes)
	}

	buf := make([]byte, frameLen)
	if _, err := io.ReadFull(c.rw, buf); err != nil {
		return Envelope{}, fmt.Errorf("read control frame payload: %w", err)
	}

	var env Envelope
	if err := json.Unmarshal(buf, &env); err != nil {
		return Envelope{}, fmt.Errorf("unmarshal control envelope: %w", err)
	}
	return env, nil
}

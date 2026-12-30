package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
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
	MsgSessionClose   MessageType = "session.close"
	MsgSessionHandoff MessageType = "session.handoff"
	MsgTurnRequest    MessageType = "turn.request"
	MsgTurnInterrupt  MessageType = "turn.interrupt"
	MsgTurnEvent      MessageType = "turn.event"
	MsgLeaseUsage     MessageType = "lease.usage"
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
	// Reverse, when set, is an invite to the joiner's own lender daemon. The
	// lender redeems it right away so both machines can borrow from each
	// other after one pairing.
	Reverse *ReverseInvite `json:"reverse,omitempty"`
}

// ReverseInvite is a joiner's single-use invite for its own lender daemon.
type ReverseInvite struct {
	Code      string `json:"code"`
	Name      string `json:"name,omitempty"`
	LAN       string `json:"lan,omitempty"`
	Tailscale string `json:"tailscale,omitempty"`
	SPKIPin   string `json:"spki_pin"`
}

// PairResponse returns pairing acceptance and the newly minted 256-bit bearer token.
type PairResponse struct {
	Accepted  bool         `json:"accepted"`
	Reason    string       `json:"reason,omitempty"`
	PeerID    string       `json:"peer_id,omitempty"`
	PeerName  string       `json:"peer_name,omitempty"`
	Token     string       `json:"token,omitempty"`
	Endpoints EndpointInfo `json:"endpoints,omitempty"`
	// ReversePaired reports that the lender also paired with the joiner's
	// daemon through PairRequest.Reverse, so it can borrow back.
	ReversePaired bool `json:"reverse_paired,omitempty"`
	// ReverseError says why pairing back failed. Lenders that predate
	// PairRequest.Reverse send neither field.
	ReverseError string `json:"reverse_error,omitempty"`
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
	// Code is AuthCodeUnpaired when the pairing no longer exists.
	Code       string `json:"code,omitempty"`
	LenderName string `json:"lender_name,omitempty"`
}

// LeaseRequest requests a quota lease from the lender.
type LeaseRequest struct {
	USDVersion     int             `json:"usd_version,omitempty"`
	Budget         proxypolicy.USD `json:"budget_pico,omitempty"`
	RequestID      string          `json:"request_id"`
	Agent          string          `json:"agent,omitempty"`
	Provider       string          `json:"provider,omitempty"`
	WeeklyPct      float64         `json:"weekly_pct,omitempty"`
	FiveHourPct    float64         `json:"five_hour_pct,omitempty"`
	MaxUSD         float64         `json:"max_usd,omitempty"`
	MaxTurns       int64           `json:"max_turns,omitempty"`
	MaxTokens      int64           `json:"max_tokens,omitempty"`
	MaxHours       float64         `json:"max_hours,omitempty"`
	AllowRollover  bool            `json:"allow_rollover,omitempty"`
	Private        bool            `json:"private,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	RequestedModel string          `json:"requested_model,omitempty"`
	WorkdirHint    string          `json:"workdir_hint,omitempty"`
	// Mode is ModeProxy or ModeChat; empty means chat (older borrowers).
	Mode string `json:"mode,omitempty"`
}

// LeaseApproval carries the lender's approval or denial of a LeaseRequest.
type LeaseApproval struct {
	USDVersion             int             `json:"usd_version,omitempty"`
	Budget                 proxypolicy.USD `json:"budget_pico,omitempty"`
	RequestID              string          `json:"request_id"`
	LeaseID                string          `json:"lease_id,omitempty"`
	Agent                  string          `json:"agent,omitempty"`
	Approved               bool            `json:"approved"`
	Reason                 string          `json:"reason,omitempty"`
	GrantedDurationSeconds int64           `json:"granted_duration_seconds,omitempty"`
	ExpiresAt              *time.Time      `json:"expires_at,omitempty"`
	ResetsAt               *time.Time      `json:"resets_at,omitempty"`
	AllowedModels          []string        `json:"allowed_models,omitempty"`
	// Model is the model the lender picked for the lease when the request
	// named none (agy picks the quota group with the most headroom).
	Model string `json:"model,omitempty"`
	// Mode echoes the granted LeaseRequest.Mode. A lender that predates
	// proxy mode leaves it empty, even for a proxy request.
	Mode string `json:"mode,omitempty"`
}

// LeaseStatus reports current lease state and quota utilization.
type LeaseStatus struct {
	TokenUsage          TokenUsage `json:"token_usage,omitzero"`
	Balance             Balance    `json:"balance,omitzero"`
	Provider            string     `json:"provider,omitempty"`
	LeaseID             string     `json:"lease_id"`
	Agent               string     `json:"agent,omitempty"`
	State               LeaseState `json:"state"`
	ExpiresAt           *time.Time `json:"expires_at,omitempty"`
	ResetsAt            *time.Time `json:"resets_at,omitempty"`
	RemainingSeconds    int64      `json:"remaining_seconds,omitempty"`
	ActiveSessions      int        `json:"active_sessions,omitempty"`
	Reason              string     `json:"reason,omitempty"`
	UsedWeeklyPct       float64    `json:"used_weekly_pct,omitempty"`
	WeeklyCapPct        float64    `json:"weekly_cap_pct,omitempty"`
	UsedFiveHourPct     float64    `json:"used_five_hour_pct,omitempty"`
	FiveHourCapPct      float64    `json:"five_hour_cap_pct,omitempty"`
	UsedUSD             float64    `json:"used_usd,omitempty"`
	MaxUSD              float64    `json:"max_usd,omitempty"`
	UsedTurns           int64      `json:"used_turns,omitempty"`
	MaxTurns            int64      `json:"max_turns,omitempty"`
	UsedTokens          int64      `json:"used_tokens,omitempty"`
	MaxTokens           int64      `json:"max_tokens,omitempty"`
	FiveHourUtilization float64    `json:"five_hour_utilization,omitempty"`
	ReservePct          int        `json:"reserve_pct,omitempty"`
	// Mode is the lease's mode (lease.usage pushes and newer lenders).
	Mode string `json:"mode,omitempty"`
	// FiveHourResetsAt is when the lender's 5-hour window resets, if known.
	FiveHourResetsAt *time.Time `json:"five_hour_resets_at,omitempty"`
	// Only sent when the agent reports a fresh account reading, including zero.
	FiveHourKnown  bool       `json:"five_hour_known,omitempty"`
	WeeklyKnown    bool       `json:"weekly_known,omitempty"`
	WeeklyResetsAt *time.Time `json:"weekly_resets_at,omitempty"`
}

// LeasePause pauses or resumes an active lease (e.g., when lender reserve is hit).
type LeasePause struct {
	LeaseID             string     `json:"lease_id"`
	Paused              bool       `json:"paused"`
	ResetsAt            *time.Time `json:"resets_at,omitempty"`
	Reason              string     `json:"reason,omitempty"`
	UsedWeeklyPct       float64    `json:"used_weekly_pct,omitempty"`
	WeeklyCapPct        float64    `json:"weekly_cap_pct,omitempty"`
	UsedFiveHourPct     float64    `json:"used_five_hour_pct,omitempty"`
	FiveHourCapPct      float64    `json:"five_hour_cap_pct,omitempty"`
	UsedUSD             float64    `json:"used_usd,omitempty"`
	MaxUSD              float64    `json:"max_usd,omitempty"`
	UsedTurns           int64      `json:"used_turns,omitempty"`
	MaxTurns            int64      `json:"max_turns,omitempty"`
	UsedTokens          int64      `json:"used_tokens,omitempty"`
	MaxTokens           int64      `json:"max_tokens,omitempty"`
	FiveHourUtilization float64    `json:"five_hour_utilization,omitempty"`
	ReservePct          int        `json:"reserve_pct,omitempty"`
}

// LeaseRevoke permanently revokes a lease from the lender side.
type LeaseRevoke struct {
	LeaseID             string     `json:"lease_id"`
	ResetsAt            *time.Time `json:"resets_at,omitempty"`
	Reason              string     `json:"reason,omitempty"`
	UsedWeeklyPct       float64    `json:"used_weekly_pct,omitempty"`
	WeeklyCapPct        float64    `json:"weekly_cap_pct,omitempty"`
	UsedFiveHourPct     float64    `json:"used_five_hour_pct,omitempty"`
	FiveHourCapPct      float64    `json:"five_hour_cap_pct,omitempty"`
	UsedUSD             float64    `json:"used_usd,omitempty"`
	MaxUSD              float64    `json:"max_usd,omitempty"`
	UsedTurns           int64      `json:"used_turns,omitempty"`
	MaxTurns            int64      `json:"max_turns,omitempty"`
	UsedTokens          int64      `json:"used_tokens,omitempty"`
	MaxTokens           int64      `json:"max_tokens,omitempty"`
	FiveHourUtilization float64    `json:"five_hour_utilization,omitempty"`
	ReservePct          int        `json:"reserve_pct,omitempty"`
}

// LeaseRelease voluntarily ends a lease from the borrower side.
type LeaseRelease struct {
	LeaseID string `json:"lease_id"`
	Reason  string `json:"reason,omitempty"`
	// Summary asks for a model-written summary in the handoff (lender permitting).
	Summary bool `json:"summary,omitempty"`
}

// SessionOpen opens (or re-attaches to) a headless Claude conversation bound
// to a lease. Reusing a SessionID re-attaches to that session's conversation.
type SessionOpen struct {
	LeaseID             string `json:"lease_id"`
	SessionID           string `json:"session_id"`
	Workdir             string `json:"workdir,omitempty"`
	SystemPromptContext string `json:"system_prompt_context,omitempty"`
	Model               string `json:"model,omitempty"`
	// Chat is set by every client that speaks the turn protocol. A lender
	// refuses opens without it: older clients expected Claude's TUI.
	Chat bool `json:"chat"`
}

// SessionOpenAck acknowledges a SessionOpen request.
type SessionOpenAck struct {
	SessionID string `json:"session_id"`
	Agent     string `json:"agent,omitempty"`
	Accepted  bool   `json:"accepted"`
	Reason    string `json:"reason,omitempty"`
	// Chat is set by lenders that speak the turn protocol.
	Chat bool `json:"chat,omitempty"`
	// Resumed reports that an earlier conversation of this session continues.
	Resumed bool `json:"resumed,omitempty"`
	// ConversationLost explains why an earlier conversation could not be resumed.
	ConversationLost string `json:"conversation_lost,omitempty"`
	// Paused is set when the lease is paused right now.
	Paused *LeasePause `json:"paused,omitempty"`
	// ExpiresAt is the lease's wall-clock expiry, if any.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// AllowedModels lists the lender's allowed models, if restricted.
	AllowedModels []string `json:"allowed_models,omitempty"`
}

// SessionClose signals that a session has ended or should be closed.
type SessionClose struct {
	SessionID string `json:"session_id"`
	ExitCode  int    `json:"exit_code,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// MaxPromptBytes caps one borrower turn.
const MaxPromptBytes = 100 * 1024

// MaxHandoffBytes caps a SessionHandoff so it fits in one control frame.
const MaxHandoffBytes = 900 * 1024

// TurnRequest starts a borrower turn. Messages on a StreamChat carry no
// lease: the stream belongs to one session.
type TurnRequest struct {
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id"`
	Prompt    string `json:"prompt"`
	// NewConversation drops the session's conversation and starts afresh.
	NewConversation bool `json:"new_conversation,omitempty"`
	// Model optionally overrides the session's model for this turn and
	// subsequent turns ("default" clears any override).
	Model string `json:"model,omitempty"`
}

// TurnInterrupt stops the running turn; the conversation is kept.
type TurnInterrupt struct {
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id,omitempty"`
}

// TurnEventKind names what a TurnEvent reports.
type TurnEventKind string

const (
	TurnTextDelta  TurnEventKind = "text_delta"
	TurnToolCall   TurnEventKind = "tool_call"
	TurnToolResult TurnEventKind = "tool_result"
	TurnUsage      TurnEventKind = "usage"
	TurnEnd        TurnEventKind = "turn_end"
	TurnError      TurnEventKind = "error"
	TurnPaused     TurnEventKind = "paused"
	TurnResumed    TurnEventKind = "resumed"
)

// TurnEvent streams what happens during a turn, plus session-wide pause and
// resume notices. Text is untrusted model output; clients sanitize it.
type TurnEvent struct {
	Balance   Balance       `json:"balance,omitzero"`
	Provider  string        `json:"provider,omitempty"`
	SessionID string        `json:"session_id"`
	TurnID    string        `json:"turn_id,omitempty"`
	Kind      TurnEventKind `json:"kind"`
	// Text is the delta (text_delta), the one-line summary (tool_call,
	// tool_result) or the message (error, paused, turn_end).
	Text    string `json:"text,omitempty"`
	Tool    string `json:"tool,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	// Interrupted marks a turn_end that did not finish normally.
	Interrupted     bool       `json:"interrupted,omitempty"`
	FiveHourPct     *float64   `json:"five_hour_pct,omitempty"`
	WeeklyPct       *float64   `json:"weekly_pct,omitempty"`
	CostUSD         *float64   `json:"cost_usd,omitempty"`
	UsedFiveHourPct *float64   `json:"used_five_hour_pct,omitempty"`
	FiveHourCapPct  *float64   `json:"five_hour_cap_pct,omitempty"`
	UsedWeeklyPct   *float64   `json:"used_weekly_pct,omitempty"`
	WeeklyCapPct    *float64   `json:"weekly_cap_pct,omitempty"`
	UsedUSD         *float64   `json:"used_usd,omitempty"`
	MaxUSD          *float64   `json:"max_usd,omitempty"`
	UsedTurns       int64      `json:"used_turns,omitempty"`
	MaxTurns        int64      `json:"max_turns,omitempty"`
	UsedTokens      int64      `json:"used_tokens,omitempty"`
	MaxTokens       int64      `json:"max_tokens,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	ResetsAt        *time.Time `json:"resets_at,omitempty"`
}

// SessionHandoff carries the record of a session that ended for good, sent
// before the session closes so the borrower can keep working elsewhere.
type SessionHandoff struct {
	LeaseID    string `json:"lease_id"`
	SessionID  string `json:"session_id"`
	Reason     string `json:"reason"`
	Summary    string `json:"summary,omitempty"`
	Transcript string `json:"transcript"`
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

	frame := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(data)))
	copy(frame[4:], data)

	c.wmu.Lock()
	defer c.wmu.Unlock()

	if _, err := c.rw.Write(frame); err != nil {
		return fmt.Errorf("write control frame: %w", err)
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

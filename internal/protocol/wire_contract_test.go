package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"reflect"
	"testing"
)

// Wire contract: these strings and JSON keys are spoken by already released
// peers. Expected values are literals on purpose; never derive them from the
// constants or structs under test.

func TestWireContract_Constants(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ got, want string }{
		{string(MsgPairRequest), "pair.request"},
		{string(MsgPairResponse), "pair.response"},
		{string(MsgPairReverse), "pair.reverse"},
		{string(MsgPairReverseResponse), "pair.reverse.response"},
		{string(MsgPeerUnpair), "peer.unpair"},
		{string(MsgPeerUnpairResponse), "peer.unpair.response"},
		{string(MsgAuthRequest), "auth.request"},
		{string(MsgAuthResponse), "auth.response"},
		{string(MsgAgentsList), "agents.list"},
		{string(MsgAgentsListResponse), "agents.list.response"},
		{string(MsgLeaseRequest), "lease.request"},
		{string(MsgLeaseApproval), "lease.approval"},
		{string(MsgLeaseStatus), "lease.status"},
		{string(MsgLeasePause), "lease.pause"},
		{string(MsgLeaseRevoke), "lease.revoke"},
		{string(MsgLeaseRelease), "lease.release"},
		{string(MsgLeaseUsage), "lease.usage"},
		{string(MsgSessionOpen), "session.open"},
		{string(MsgSessionOpenAck), "session.open.ack"},
		{string(MsgSessionClose), "session.close"},
		{string(MsgSessionHandoff), "session.handoff"},
		{string(MsgTurnRequest), "turn.request"},
		{string(MsgTurnInterrupt), "turn.interrupt"},
		{string(MsgTurnEvent), "turn.event"},
		{string(MsgHeartbeat), "heartbeat"},
		{string(MsgHeartbeatAck), "heartbeat.ack"},
		{string(MsgError), "error"},

		{string(LeasePending), "pending"},
		{string(LeaseActive), "active"},
		{string(LeasePaused), "paused"},
		{string(LeaseRevoked), "revoked"},
		{string(LeaseReleased), "released"},
		{string(LeaseExpired), "expired"},

		{string(TurnTextDelta), "text_delta"},
		{string(TurnToolCall), "tool_call"},
		{string(TurnToolResult), "tool_result"},
		{string(TurnUsage), "usage"},
		{string(TurnEnd), "turn_end"},
		{string(TurnError), "error"},
		{string(TurnPaused), "paused"},
		{string(TurnResumed), "resumed"},

		{ModeProxy, "proxy"},
		{ModeChat, "chat"},
		{AuthCodeUnpaired, "unpaired"},
		{AgentOpenCodeGo, "opencode-go"},
		{string(QuotaPercentWindows), "percent_windows"},
		{string(QuotaUSDTokensTurns), "usd_tokens_turns"},
		{HeaderResetsAt, "X-Agent-Lend-Resets-At"},
		{HeaderRefusal, "X-Agent-Lend-Refusal"},
		{HeaderWire, "X-Agent-Lend-Wire"},
	} {
		if c.got != c.want {
			t.Errorf("wire value = %q, want %q", c.got, c.want)
		}
	}
	for _, c := range []struct {
		got  StreamType
		want uint8
	}{{StreamControl, 1}, {StreamMCP, 3}, {StreamChat, 4}, {StreamAPI, 5}} {
		if uint8(c.got) != c.want {
			t.Errorf("stream type %s = %d, want %d", c.got, c.got, c.want)
		}
	}
}

func canonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// payload decodes golden strictly and encodes it again. golden must set every
// field, so a renamed, dropped, retyped or newly added key all fail.
func payload[T any](golden string) func(*testing.T) {
	return func(t *testing.T) {
		var v T
		dec := json.NewDecoder(bytes.NewReader([]byte(golden)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		for i, rv := 0, reflect.ValueOf(v); i < rv.NumField(); i++ {
			if rv.Field(i).IsZero() {
				t.Errorf("golden does not cover field %s", rv.Type().Field(i).Name)
			}
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := canonicalJSON(t, out), canonicalJSON(t, []byte(golden)); got != want {
			t.Errorf("payload JSON changed\n got %s\nwant %s", got, want)
		}
	}
}

func TestWireContract_Payloads(t *testing.T) {
	t.Parallel()
	const (
		at       = `"2026-01-02T03:04:05Z"`
		balance  = `{"version":1,"sequence":2,"limit":3,"confirmed":4,"calculated":5,"reserved":6,"uncertain":7}`
		counters = `"used_weekly_pct":1.5,"weekly_cap_pct":2.5,"used_five_hour_pct":3.5,"five_hour_cap_pct":4.5,"used_usd":5.5,"max_usd":6.5,"used_turns":7,"max_turns":8,"used_tokens":9,"max_tokens":10`
		reverse  = `{"code":"c","name":"n","lan":"l","tailscale":"t","spki_pin":"p"}`
		pause    = `{"lease_id":"l","paused":true,"resets_at":` + at + `,"reason":"r",` + counters + `,"five_hour_utilization":11.5,"reserve_pct":25}`
	)
	for name, check := range map[string]func(*testing.T){
		"envelope":              payload[Envelope](`{"type":"lease.request","id":"1","ts":` + at + `,"payload":{"a":1}}`),
		"pair.request":          payload[PairRequest](`{"code":"c","peer_name":"n","peer_spki":"s","endpoints":{"lan":"l","tailscale":"t"},"reverse":` + reverse + `}`),
		"pair.response":         payload[PairResponse](`{"accepted":true,"reason":"r","peer_id":"p","peer_name":"n","token":"t","endpoints":{"lan":"l","tailscale":"t"},"reverse_paired":true,"reverse_error":"e"}`),
		"pair.reverse":          payload[ReverseInvite](reverse),
		"pair.reverse.response": payload[PairReverseResponse](`{"paired":true,"error":"e"}`),
		"peer.unpair.response":  payload[PeerUnpairResponse](`{"removed":true}`),
		"auth.request":          payload[AuthRequest](`{"peer_id":"p","token":"t"}`),
		"auth.response":         payload[AuthResponse](`{"authenticated":true,"reason":"r","code":"unpaired","lender_name":"n"}`),
		"agents.list.response": payload[AgentsListResponse](`{"agents":[{"usd_version":1,"name":"codex","available":true,"reason":"r","quota_kind":"percent_windows","codex_five_hour":true,
			"experimental":true,"providers":["a"],"modes":["proxy"],"proxy_version":2,"proxy_providers":["b"],
			"models":[{"id":"m","group":"g","five_hour_pct":1.5,"weekly_pct":2.5}],
			"usage":{"five_hour_pct":1.5,"five_hour_resets_at":` + at + `,"weekly_pct":2.5,"weekly_resets_at":` + at + `,"reserve_pct":25,"observed_at":` + at + `}}]}`),
		"lease.request": payload[LeaseRequest](`{"usd_version":1,"budget_pico":2,"request_id":"r","agent":"claude","provider":"p","weekly_pct":1.5,"five_hour_pct":2.5,
			"max_usd":3.5,"max_turns":4,"max_tokens":5,"max_hours":6.5,"allow_rollover":true,"private":true,"reason":"why","requested_model":"m","workdir_hint":"w","mode":"proxy"}`),
		"lease.approval": payload[LeaseApproval](`{"usd_version":1,"budget_pico":2,"request_id":"r","lease_id":"l","agent":"claude","approved":true,"reason":"why",
			"granted_duration_seconds":3600,"expires_at":` + at + `,"resets_at":` + at + `,"allowed_models":["m"],"model":"m","mode":"proxy"}`),
		"lease.status": payload[LeaseStatus](`{"token_usage":{"aggregate":1,"sequence":2,"in_flight":true,"legacy":true,"requests":3,"input":4,"cached":5,"cache_write":6,"output":7,"reasoning":8,"incomplete":9,"pending":true},
			"balance":` + balance + `,"provider":"p","lease_id":"l","agent":"claude","state":"active","expires_at":` + at + `,"resets_at":` + at + `,"remaining_seconds":1,"active_sessions":2,"reason":"r",` + counters + `,
			"five_hour_utilization":11.5,"reserve_pct":25,"mode":"proxy","five_hour_resets_at":` + at + `,"five_hour_known":true,"weekly_known":true,"weekly_resets_at":` + at + `}`),
		"lease.pause":   payload[LeasePause](pause),
		"lease.revoke":  payload[LeaseRevoke](`{"lease_id":"l","resets_at":` + at + `,"reason":"r",` + counters + `,"five_hour_utilization":11.5,"reserve_pct":25}`),
		"lease.release": payload[LeaseRelease](`{"lease_id":"l","reason":"r","summary":true}`),
		"session.open":  payload[SessionOpen](`{"lease_id":"l","session_id":"s","workdir":"w","system_prompt_context":"c","model":"m","chat":true}`),
		"session.open.ack": payload[SessionOpenAck](`{"session_id":"s","agent":"a","accepted":true,"reason":"r","chat":true,"resumed":true,"conversation_lost":"why","paused":` + pause + `,
			"expires_at":` + at + `,"allowed_models":["m"]}`),
		"session.close":   payload[SessionClose](`{"session_id":"s","exit_code":3,"reason":"r"}`),
		"session.handoff": payload[SessionHandoff](`{"lease_id":"l","session_id":"s","reason":"r","summary":"sum","transcript":"t"}`),
		"turn.request":    payload[TurnRequest](`{"session_id":"s","turn_id":"t","prompt":"p","new_conversation":true,"model":"m"}`),
		"turn.interrupt":  payload[TurnInterrupt](`{"session_id":"s","turn_id":"t"}`),
		"turn.event": payload[TurnEvent](`{"balance":` + balance + `,"provider":"p","session_id":"s","turn_id":"t","kind":"text_delta","text":"x","tool":"y","is_error":true,"interrupted":true,
			"five_hour_pct":1.5,"weekly_pct":2.5,"cost_usd":3.5,` + counters + `,"expires_at":` + at + `,"resets_at":` + at + `}`),
		"heartbeat":     payload[Heartbeat](`{"seq":1,"sent_at":` + at + `}`),
		"heartbeat.ack": payload[HeartbeatAck](`{"seq":1,"sent_at":` + at + `,"received_at":` + at + `}`),
		"error":         payload[ErrorMessage](`{"code":"c","message":"m","ref_id":"r"}`),
	} {
		t.Run(name, check)
	}
}

// Control frames are a 4-byte big-endian length followed by the envelope.
func TestWireContract_ControlFrame(t *testing.T) {
	t.Parallel()
	const body = `{"type":"lease.release","id":"7","ts":"2026-01-02T03:04:05Z","payload":{"lease_id":"l"}}`
	var in bytes.Buffer
	_ = binary.Write(&in, binary.BigEndian, uint32(len(body)))
	in.WriteString(body)
	env, err := NewControlCodec(&in).ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := NewControlCodec(&out).WriteEnvelope(env); err != nil {
		t.Fatal(err)
	}
	if got := binary.BigEndian.Uint32(out.Bytes()); int(got) != out.Len()-4 {
		t.Errorf("frame length %d for %d bytes", got, out.Len()-4)
	}
	if got, want := canonicalJSON(t, out.Bytes()[4:]), canonicalJSON(t, []byte(body)); got != want {
		t.Errorf("frame = %s, want %s", got, want)
	}
}

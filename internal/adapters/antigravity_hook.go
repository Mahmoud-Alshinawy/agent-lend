package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

const maxAgyHookInput = 1 << 20

// AgyHookEvent is the part of an Antigravity hook payload agent-lend uses.
// It is what `agent-lend _agy-hook` reports to the daemon.
type AgyHookEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id,omitempty"`
	// ToolName is the tool for PreToolUse and PostToolUse.
	ToolName string `json:"tool_name,omitempty"`
	// RemoteTool reports a call to one of the `remote` server's tools.
	RemoteTool bool `json:"remote_tool,omitempty"`
	// InvocationNum is the model call's index within the turn for
	// PreInvocation; 0 starts a new user turn. It is -1 for other events.
	InvocationNum int `json:"invocation_num"`
}

// LeaseStatus is the daemon's answer to a hook event.
type LeaseStatus struct {
	Active bool
	// Reason is shown to the agent and the borrower when Active is false.
	Reason string
}

// LeaseStatusFunc reports a hook event to the daemon and returns whether the
// lease may continue. An error is treated as an inactive lease.
type LeaseStatusFunc func(ctx context.Context, ev AgyHookEvent) (LeaseStatus, error)

// agyHookInput is the camelCase hook payload Antigravity writes to stdin.
type agyHookInput struct {
	HookEventName  string `json:"hookEventName"`
	ConversationID string `json:"conversationId"`
	ToolCall       *struct {
		Name string                     `json:"name"`
		Args map[string]json.RawMessage `json:"args"`
	} `json:"toolCall"`
	InvocationNum *int `json:"invocationNum"`
}

// Hook outputs. Antigravity parses them strictly, so they carry only
// documented keys.
type agyToolDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

type agyErrorStep struct {
	ErrorMessage struct {
		UserMessage string `json:"userMessage"`
	} `json:"errorMessage"`
}

type agyInvocationResult struct {
	InjectSteps         []agyErrorStep `json:"injectSteps,omitempty"`
	TerminationBehavior string         `json:"terminationBehavior,omitempty"`
}

// HandleAgyHook implements `agent-lend _agy-hook`. It reads one Antigravity
// hook payload from stdin and writes the decision to stdout.
//
//   - PreToolUse: allows only the `remote` MCP tools, and only while the
//     lease is active. Every built-in tool is denied.
//   - PreInvocation: ends the run before the model is called when the lease
//     is paused or revoked.
//   - PostToolUse and Stop: report the event and change nothing. Stop never
//     asks the agent to continue.
//
// Each event is passed to leaseStatus, which also lets the daemon count turns
// with an AgyTurnTracker. Antigravity treats a crashed or silent hook as
// "allow", so every path writes a valid decision, and anything unexpected
// denies.
func HandleAgyHook(ctx context.Context, stdin io.Reader, stdout io.Writer, leaseStatus LeaseStatusFunc) error {
	raw, readErr := io.ReadAll(io.LimitReader(stdin, maxAgyHookInput+1))
	if readErr == nil && len(raw) > maxAgyHookInput {
		readErr = errors.New("hook payload is too large")
	}
	var in agyHookInput
	if readErr == nil {
		readErr = json.Unmarshal(raw, &in)
	}
	if readErr != nil {
		// Antigravity treats a non-zero exit as fail-open ("allow"), so emit a
		// valid deny JSON on stdout and return nil when the write succeeds.
		return writeJSON(stdout, agyToolDecision{Decision: "deny", Reason: "agent-lend could not read the hook payload"})
	}
	ev := agyEvent(in)

	switch ev.Event {
	case "PreToolUse":
		if !ev.RemoteTool {
			_, _ = callLeaseStatus(ctx, leaseStatus, ev)
			return writeJSON(stdout, agyToolDecision{Decision: "deny", Reason: "agent-lend allows only the remote MCP tools, which run on the borrower's machine"})
		}
		st, err := callLeaseStatus(ctx, leaseStatus, ev)
		if err != nil || !st.Active {
			return writeJSON(stdout, agyToolDecision{Decision: "deny", Reason: inactiveReason(st, err)})
		}
		return writeJSON(stdout, agyToolDecision{Decision: "allow"})
	case "PreInvocation":
		st, err := callLeaseStatus(ctx, leaseStatus, ev)
		if err != nil || !st.Active {
			var step agyErrorStep
			step.ErrorMessage.UserMessage = inactiveReason(st, err)
			return writeJSON(stdout, agyInvocationResult{InjectSteps: []agyErrorStep{step}, TerminationBehavior: "terminate"})
		}
		return writeJSON(stdout, agyInvocationResult{})
	case "PostToolUse", "Stop":
		_, _ = callLeaseStatus(ctx, leaseStatus, ev)
		return writeJSON(stdout, struct{}{})
	default:
		_, _ = callLeaseStatus(ctx, leaseStatus, ev)
		return writeJSON(stdout, agyToolDecision{Decision: "deny", Reason: "agent-lend: unknown hook event"})
	}
}

func agyEvent(in agyHookInput) AgyHookEvent {
	ev := AgyHookEvent{Event: in.HookEventName, ConversationID: in.ConversationID, InvocationNum: -1}
	if in.InvocationNum != nil {
		ev.InvocationNum = *in.InvocationNum
	}
	if in.ToolCall != nil {
		ev.ToolName = in.ToolCall.Name
		ev.RemoteTool = isRemoteAgyTool(in.ToolCall.Name, in.ToolCall.Args)
	}
	return ev
}

// isRemoteAgyTool recognizes the two ways Antigravity calls an MCP tool: the
// lazy `call_mcp_tool` with ServerName and ToolName arguments, and eager
// tools named mcp_<server>_<tool>. Only the canonical remote tools pass.
func isRemoteAgyTool(name string, args map[string]json.RawMessage) bool {
	name = strings.ToLower(name)
	if tool, ok := strings.CutPrefix(name, "mcp_"+remoteServer+"_"); ok {
		return protocol.IsCanonicalRemoteTool(tool)
	}
	if name != "call_mcp_tool" && name != "mcp_tool" {
		return false
	}
	server := stringArg(args, "ServerName", "serverName", "server_name")
	tool := stringArg(args, "ToolName", "toolName", "tool_name")
	return server == remoteServer && protocol.IsCanonicalRemoteTool(tool)
}

func stringArg(args map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		var s string
		if raw, ok := args[k]; ok && json.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	return ""
}

func callLeaseStatus(ctx context.Context, fn LeaseStatusFunc, ev AgyHookEvent) (LeaseStatus, error) {
	if fn == nil {
		return LeaseStatus{}, errors.New("no lease status source")
	}
	return fn(ctx, ev)
}

func inactiveReason(st LeaseStatus, err error) string {
	switch {
	case err != nil:
		return "agent-lend could not confirm the lease is active"
	case st.Reason != "":
		return "agent-lend: " + st.Reason
	default:
		return "agent-lend: the lease is paused or has ended"
	}
}

func writeJSON(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// AgyTurnTracker counts user turns monotonically across a session from hook
// events, for the daemon side of `_agy-hook`. Counting session-wide prevents
// NewConversation from resetting the counter below the QuotaEngine watermark.
type AgyTurnTracker struct {
	mu         sync.Mutex
	totalTurns int64
}

// Observe records ev. It returns a sample when ev starts a new user turn
// (PreInvocation with invocation 0).
func (t *AgyTurnTracker) Observe(ev AgyHookEvent) (TelemetrySample, bool) {
	if ev.Event != "PreInvocation" || ev.InvocationNum != 0 {
		return TelemetrySample{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.totalTurns++
	return TelemetrySample{Turns: t.totalTurns}, true
}

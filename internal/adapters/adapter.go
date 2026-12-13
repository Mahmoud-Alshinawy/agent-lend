// Package adapters launches third-party coding agents (OpenAI Codex, OpenCode
// and the Google Antigravity CLI) for a lease.
//
// Every launch is headless and runs one turn at a time. An interactive agent
// TUI hands the borrower a local shell escape (`!cmd`) on the lender's machine,
// so adapters never build a TUI launch. Each turn runs the agent in a private
// ephemeral directory with every built-in tool disabled. The only tools left
// are the `remote` MCP server's, and those run on the borrower's machine
// through `agent-lend _mcp-bridge`.
package adapters

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/agent-lend/agent-lend/internal/platform"
)

var (
	// ErrUnknownAgent reports a lease request naming an agent no adapter handles.
	ErrUnknownAgent = errors.New("unknown agent")
	// ErrExperimentalAgent reports an experimental adapter requested while the
	// lender has not set allow_experimental_agents.
	ErrExperimentalAgent = errors.New("agent is experimental and disabled by lender config")
)

// Adapter prepares isolated, locked-down launches of one coding agent.
type Adapter interface {
	// Name is the canonical agent name used in lease requests.
	Name() string
	// Aliases are extra names that resolve to this adapter.
	Aliases() []string
	// Experimental adapters cannot prove their lockdown and are refused
	// unless the lender opts in.
	Experimental() bool
	// Detect checks that the agent binary and its credentials are usable,
	// for `init` and `doctor`.
	Detect(ctx context.Context) DetectResult
	// Prepare builds the session's ephemeral directory, config and env.
	// The caller must call LaunchSpec.Cleanup when the session ends.
	Prepare(ctx context.Context, opts PrepareOpts) (*LaunchSpec, error)
	// StartTelemetry reports usage from the agent's own files until stop is
	// called. stop blocks until the last sample has been delivered.
	StartTelemetry(ctx context.Context, spec *LaunchSpec, onSample func(TelemetrySample)) (stop func(), err error)
	// Limits reports which lease caps this agent's telemetry can enforce.
	Limits() QuotaCapabilities
}

// EphemeralDirMaker creates private (0700) temporary directories.
// platform.Platform satisfies it.
type EphemeralDirMaker interface {
	CreateEphemeralDir(prefix string) (*platform.EphemeralDir, error)
}

// PrepareOpts configures one borrower session.
type PrepareOpts struct {
	ProxyURL, ProxyKey string
	// SessionID names the session; it becomes part of the ephemeral dir name.
	SessionID string
	// SelfExe is the agent-lend executable that serves `_mcp-bridge` and
	// `_agy-hook`.
	SelfExe string
	// Model is the borrower's requested model; empty uses the agent default.
	Model string
	// Provider is the OpenCode integration the lease may use, such as "openai".
	// Other adapters ignore it. Prepare copies the lender's API key for this
	// integration into the session, so the lender must check a borrower's
	// choice against its own allowlist before calling Prepare; otherwise a
	// borrower could pick any key the lender has stored.
	Provider string
	// BorrowerWorkdir is the borrower's working directory, quoted in the
	// agent instructions.
	BorrowerWorkdir string
	// SystemPromptContext is borrower-supplied context, capped at
	// MaxInstructionBytes together with the built-in instructions.
	SystemPromptContext string
	// Private asks the agent to keep no conversation history. Session dirs are
	// wiped on Cleanup either way.
	Private bool
	// IPCEnv holds the AGENT_LEND_* KEY=VALUE pairs the MCP bridge and hooks
	// need. They are passed through the environment, never through argv.
	IPCEnv []string
	// BaseEnv is the environment to start from; nil means os.Environ().
	BaseEnv []string
	// Dirs creates the session's ephemeral directory.
	Dirs EphemeralDirMaker
}

// LaunchSpec describes how to run the agent for one session. The lender runs
// one process per turn: Command with TurnArgs, environment Env and working
// directory Dir, with stdin connected to an empty reader.
type LaunchSpec struct {
	Command      string
	Env          []string
	Dir          string
	EphemeralDir string
	// Cleanup wipes the ephemeral directory. It is safe to call more than once.
	Cleanup func() error

	turnArgs  func(prompt, resumeID string) ([]string, error)
	newParser func() ExecStreamParser
	// telemetryDir and telemetryEnv locate the agent's own usage records.
	telemetryDir string
	telemetryEnv []string
	// turns tells a quota poller when a turn starts and ends; the
	// adapter's parser signals it. Nil for agents that don't poll.
	turns *turnSignal
	// quotaModel is the display family of the lease's model ("Gemini 4
	// Neon"), used to pick its quota group; empty when unknown.
	quotaModel string
}

// TurnArgs returns the argv (without Command) for one turn. resumeID is empty
// for the first turn; later turns pass the SessionID of the previous turn's
// turn_end event. resumeID comes from agent output, so it is validated here.
//
// Each adapter passes the prompt so the agent's flag parser can't read it as
// an option. A prompt starting with "/", "!" or "#" also gets a leading
// zero-width space, so no agent can treat it as a slash command, a shell
// escape or a memory note. Codex exec and OpenCode run were verified to treat
// such prompts as text anyway; Antigravity could not be checked.
func (s *LaunchSpec) TurnArgs(prompt, resumeID string) ([]string, error) {
	if s == nil || s.turnArgs == nil {
		return nil, errors.New("launch spec has no turn builder")
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("prompt must not be empty")
	}
	if resumeID != "" && !validResumeID(resumeID) {
		return nil, fmt.Errorf("invalid resume id %q", resumeID)
	}
	return s.turnArgs(neutralizePrompt(prompt), resumeID)
}

// zeroWidthSpace keeps a prompt's first character from being read as a
// command prefix.
const zeroWidthSpace = "\u200b"

func neutralizePrompt(prompt string) string {
	trimmed := strings.TrimLeft(prompt, " \t\r\n")
	switch {
	case strings.HasPrefix(trimmed, "/"), strings.HasPrefix(trimmed, "!"), strings.HasPrefix(trimmed, "#"):
		return zeroWidthSpace + prompt
	}
	return prompt
}

// NewParser returns a parser for this agent's turn output. Use one parser
// for the whole session: usage totals accumulate across turns.
func (s *LaunchSpec) NewParser() ExecStreamParser {
	if s == nil || s.newParser == nil {
		return nil
	}
	return s.newParser()
}

// ExecStreamParser turns an agent's JSON output into ExecEvents.
type ExecStreamParser interface {
	// Parse handles one line of the turn's stdout.
	Parse(line []byte) []ExecEvent
	// Finish is called once the turn's process has exited. It always
	// returns a turn_end event.
	Finish() []ExecEvent
}

// ExecEventKind classifies an ExecEvent.
type ExecEventKind string

const (
	EventTextDelta  ExecEventKind = "text_delta"
	EventToolCall   ExecEventKind = "tool_call"
	EventToolResult ExecEventKind = "tool_result"
	EventUsage      ExecEventKind = "usage"
	EventTurnEnd    ExecEventKind = "turn_end"
	EventError      ExecEventKind = "error"
)

// ExecEvent is one agent-neutral item of turn output for the borrower.
type ExecEvent struct {
	Kind      ExecEventKind
	Text      string           // text_delta, error
	ToolName  string           // tool_call, tool_result
	ToolBrief string           // one-line args or result summary, never full file contents
	IsError   bool             // tool_result
	Sample    *TelemetrySample // usage
	SessionID string           // turn_end: the agent's resumable conversation id
}

// TelemetrySample is a usage reading for one session.
//
// Counters (tokens, turns, cost) are cumulative for the session and never
// decrease, so consumers can merge samples from several sources by taking the
// larger value. Window percentages and reset times are point-in-time readings.
// A nil pointer or zero counter means the agent did not report that value.
// Adapters never estimate a value the agent did not report.
type TelemetrySample struct {
	FiveHourUsedPct  *float64
	FiveHourResetsAt *int64 // Unix seconds
	SevenDayUsedPct  *float64
	SevenDayResetsAt *int64 // Unix seconds
	TotalCostUSD     *float64
	InputTokens      int64
	OutputTokens     int64
	Turns            int64
}

// UsageProber is implemented by adapters that can read the lender's current
// quota windows on demand, so the lender can refuse a lease that would start
// inside its reserve. model is the borrower's requested model, or empty.
type UsageProber interface {
	ProbeUsage(ctx context.Context, model string) (TelemetrySample, error)
}

// ModelGroup is a set of models that share one quota, with its current
// windows. A nil window has no reading (agy disables the 5h bucket once the
// weekly limit is hit).
type ModelGroup struct {
	Name             string
	Models           []string // model ids, as the agent's --model takes them
	FiveHourUsedPct  *float64
	FiveHourResetsAt *int64 // Unix seconds
	SevenDayUsedPct  *float64
	SevenDayResetsAt *int64 // Unix seconds
}

// ModelLister is implemented by adapters whose quota depends on the model,
// so the lender can offer only models with quota left.
type ModelLister interface {
	ModelGroups(ctx context.Context) ([]ModelGroup, error)
}

// QuotaCapabilities lists the lease caps an adapter's telemetry can enforce.
type QuotaCapabilities struct {
	FiveHourPct bool
	WeeklyPct   bool
	USD         bool
	Tokens      bool
	Turns       bool
}

// HasPercentWindows reports whether the lender's safety reserve can apply.
func (q QuotaCapabilities) HasPercentWindows() bool {
	return q.FiveHourPct || q.WeeklyPct
}

// DetectResult reports whether an agent is installed and signed in.
type DetectResult struct {
	Agent        string
	Binary       string // resolved path; empty when not found
	Version      string
	AuthOK       bool
	Experimental bool
	// CheckFailed distinguishes a broken CLI or failed probe from no login.
	CheckFailed bool
	// A lender runs the local agent only for chat. A working proxy may
	// still have a CLI too old for chat's verified tool restrictions.
	ChatProblem  string
	ProxyProblem string
	// Problem prevents lending in either mode.
	Problem string
	// KeyProviders lists the integrations signed in with an API key (OpenCode
	// only). Names only: credentials never leave the adapter.
	KeyProviders []string
}

// Usable reports whether a lender-side chat can start.
func (d DetectResult) Usable() bool {
	return d.Binary != "" && d.AuthOK && d.Problem == "" && d.ChatProblem == ""
}

// Registry looks up adapters by name or alias.
type Registry struct {
	mu      sync.RWMutex
	ordered []Adapter
	byName  map[string]Adapter
}

// NewRegistry builds a registry. Names and aliases must be unique.
func NewRegistry(list ...Adapter) (*Registry, error) {
	r := &Registry{byName: make(map[string]Adapter)}
	for _, a := range list {
		if err := r.add(a); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// DefaultRegistry holds the Codex, OpenCode and Antigravity adapters.
func DefaultRegistry() *Registry {
	r, err := NewRegistry(NewCodex(), NewOpenCode(), NewAntigravity())
	if err != nil {
		panic(err) // the built-in names are fixed and distinct
	}
	return r
}

func (r *Registry) add(a Adapter) error {
	if a == nil {
		return errors.New("nil adapter")
	}
	keys := append([]string{a.Name()}, a.Aliases()...)
	for _, k := range keys {
		k = normalizeAgentName(k)
		if k == "" {
			return fmt.Errorf("adapter %q has an empty name or alias", a.Name())
		}
		if _, dup := r.byName[k]; dup {
			return fmt.Errorf("agent name %q registered twice", k)
		}
	}
	for _, k := range keys {
		r.byName[normalizeAgentName(k)] = a
	}
	r.ordered = append(r.ordered, a)
	return nil
}

// Lookup finds an adapter by name or alias, ignoring case.
func (r *Registry) Lookup(name string) (Adapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.byName[normalizeAgentName(name)]
	return a, ok
}

// Resolve finds the adapter for a lease. It refuses experimental adapters
// unless allowExperimental (the lender's allow_experimental_agents) is set.
func (r *Registry) Resolve(name string, allowExperimental bool) (Adapter, error) {
	a, ok := r.Lookup(name)
	if !ok {
		return nil, fmt.Errorf("%w: %q (known: %s)", ErrUnknownAgent, name, strings.Join(r.Names(), ", "))
	}
	if a.Experimental() && !allowExperimental {
		return nil, fmt.Errorf("%w: %q; set allow_experimental_agents to true in the lender config to lend it", ErrExperimentalAgent, a.Name())
	}
	return a, nil
}

// All returns the adapters in registration order.
func (r *Registry) All() []Adapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]Adapter(nil), r.ordered...)
}

// Names returns every canonical name and alias, sorted.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.byName))
	for k := range r.byName {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func normalizeAgentName(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type agyFixture struct {
	agy    *Antigravity
	dirs   *tempDirs
	runner *fakeRunner
}

func newAgyFixture(t *testing.T, loginErr error) *agyFixture {
	t.Helper()
	f := &agyFixture{dirs: newTempDirs(t)}
	f.runner = &fakeRunner{handle: func(req runRequest) ([]byte, error) {
		switch strings.Join(req.Args, " ") {
		case "--version":
			return []byte("1.5.29\n"), nil
		case "usage --json":
			return []byte(`{}`), loginErr
		}
		return nil, errors.New("unexpected command")
	}}
	f.agy = &Antigravity{Binary: testBinary(t), goos: "linux", run: f.runner.run}
	return f
}

func (f *agyFixture) opts() PrepareOpts {
	return PrepareOpts{
		SessionID:       "s1",
		SelfExe:         "/opt/agent-lend/bin/agent-lend",
		BorrowerWorkdir: "/home/borrower/proj",
		IPCEnv:          []string{"AGENT_LEND_IPC_SECRET=s3cret"},
		BaseEnv:         []string{"PATH=/usr/bin", "HOME=/home/lender", "AGENT_LEND_IPC_SECRET=stale"},
		Dirs:            f.dirs,
	}
}

func TestAgyPrepare(t *testing.T) {
	f := newAgyFixture(t, nil)
	spec, err := f.agy.Prepare(context.Background(), f.opts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = spec.Cleanup() }()
	root := spec.EphemeralDir
	home := filepath.Join(root, "home")
	if got, _ := envValue(spec.Env, "HOME"); got != home {
		t.Fatalf("HOME = %q, want %q", got, home)
	}
	if got, _ := envValue(spec.Env, "AGENT_LEND_IPC_SECRET"); got != "s3cret" {
		t.Fatalf("IPC secret = %q", got)
	}
	if spec.Dir != filepath.Join(root, "workspace") {
		t.Fatalf("Dir = %q", spec.Dir)
	}
	// The login check ran with the redirected HOME, never the lender's.
	login := f.runner.callsWith("usage", "--json")
	if len(login) != 1 {
		t.Fatalf("login check ran %d times", len(login))
	}
	if got, _ := envValue(login[0].Env, "HOME"); got != home {
		t.Fatalf("login HOME = %q", got)
	}

	var mcp, hooks, settings map[string]any
	for path, v := range map[string]*map[string]any{
		filepath.Join(spec.Dir, ".agents", "mcp_config.json"): &mcp,
		filepath.Join(spec.Dir, ".agents", "hooks.json"):      &hooks,
		filepath.Join(root, "settings.json"):                  &settings,
	} {
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, v) != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if strings.Contains(string(data), "s3cret") {
			t.Fatalf("%s holds the IPC secret", path)
		}
	}
	servers := mcp["mcpServers"].(map[string]any)
	if len(servers) != 1 || servers["remote"].(map[string]any)["command"] != "/opt/agent-lend/bin/agent-lend" {
		t.Fatalf("mcp servers = %v", servers)
	}
	events := hooks["agent-lend"].(map[string]any)
	for _, name := range []string{"PreToolUse", "PostToolUse", "PreInvocation", "Stop"} {
		if events[name] == nil {
			t.Errorf("hook %s missing", name)
		}
	}
	if !strings.Contains(string(mustJSON(t, hooks)), "'/opt/agent-lend/bin/agent-lend' _agy-hook") {
		t.Errorf("hook command = %s", mustJSON(t, hooks))
	}
	perms := settings["permissions"].(map[string]any)
	if len(perms["deny"].([]any)) != len(agyDeniedPermissions) {
		t.Errorf("deny = %v", perms["deny"])
	}
	if allow := perms["allow"].([]any); len(allow) != 1 || allow[0] != "mcp(remote/*)" {
		t.Errorf("allow = %v", allow)
	}

	first, err := spec.TurnArgs("/logout", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first[0], "--print=") || !strings.HasSuffix(first[0], "---\n\n\u200b/logout") || !strings.Contains(first[0], "/home/borrower/proj") {
		t.Fatalf("first turn = %q", first[0])
	}
	if !containsString(first, "--disable-slash-commands") || containsString(first, "--conversation") {
		t.Fatalf("first turn args = %q", first)
	}
	next, err := spec.TurnArgs("--yolo", "conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if next[0] != "--print=--yolo" || next[len(next)-1] != "conv-1" {
		t.Fatalf("resume args = %q", next)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAgyPrepareFailsClosedWithoutLogin(t *testing.T) {
	f := newAgyFixture(t, errors.New("not signed in"))
	_, err := f.agy.Prepare(context.Background(), f.opts())
	if err == nil || !strings.Contains(err.Error(), "keyring") {
		t.Fatalf("err = %v", err)
	}
	if left := f.dirs.entries(t); len(left) != 0 {
		t.Fatalf("failed Prepare left %v", left)
	}
}

func TestAgyWindowsRedirectsUserProfile(t *testing.T) {
	a := &Antigravity{goos: "windows"}
	env := a.isolatedEnv([]string{"USERPROFILE=C:\\Users\\lender", "HOME=x"}, `C:\s\home`, nil)
	if got, _ := envValue(env, "USERPROFILE"); got != `C:\s\home` {
		t.Fatalf("USERPROFILE = %q", got)
	}
}

func TestAgyDetect(t *testing.T) {
	f := newAgyFixture(t, nil)
	if res := f.agy.Detect(context.Background()); !res.Usable() || !res.Experimental || res.Version != "1.5.29" {
		t.Fatalf("Detect = %+v", res)
	}
	f = newAgyFixture(t, errors.New("signed out"))
	if res := f.agy.Detect(context.Background()); res.AuthOK || !strings.Contains(res.Problem, "keyring") {
		t.Fatalf("Detect = %+v", res)
	}
}

func TestAgyParser(t *testing.T) {
	p := &agyParser{}
	turn1 := []string{
		`{"event":"init","conversation_id":"conv-1"}`,
		`{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"user_input"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Hel"}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"mcp_remote_read_file","tool_info":{"name":"mcp_remote_read_file","parameters":{"path":"go.mod"}}}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_info":{"name":"mcp_remote_read_file","output":"module x"}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_info":{"name":"run_command","error":{"type":"DENIED","message":"denied by hook\nmore"}}}}`,
		`{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":100,"output_tokens":9}}}`,
	}
	var events []ExecEvent
	for _, l := range turn1 {
		events = append(events, p.Parse([]byte(l))...)
	}
	events = append(events, p.Finish()...)
	want := []ExecEventKind{EventTextDelta, EventToolCall, EventToolResult, EventToolCall, EventToolResult, EventUsage, EventTurnEnd}
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	for i, k := range want {
		if events[i].Kind != k {
			t.Fatalf("event %d = %+v, want %s", i, events[i], k)
		}
	}
	if events[1].ToolName != "mcp_remote_read_file" || !strings.Contains(events[1].ToolBrief, "go.mod") {
		t.Errorf("call = %+v", events[1])
	}
	if !strings.HasPrefix(events[2].ToolBrief, "ok (") {
		t.Errorf("result = %+v", events[2])
	}
	if !events[4].IsError || !strings.HasPrefix(events[4].ToolBrief, "denied by hook") {
		t.Errorf("denied = %+v", events[4])
	}
	if s := events[5].Sample; s.InputTokens != 100 || s.Turns != 1 || s.TotalCostUSD != nil {
		t.Errorf("usage = %+v", s)
	}
	if events[6].SessionID != "conv-1" {
		t.Errorf("turn_end = %+v", events[6])
	}

	// The next turn runs in a new process; its usage starts at zero again.
	turn2 := p.Parse([]byte(`{"event":"result","result":{"conversation_id":"conv-1","status":"ERROR","error":"quota exhausted","usage":{"input_tokens":50,"output_tokens":1}}}`))
	if len(turn2) != 2 || turn2[0].Sample.InputTokens != 150 || turn2[0].Sample.Turns != 2 {
		t.Fatalf("turn 2 = %+v", turn2)
	}
	if turn2[1].Kind != EventError || turn2[1].Text != "quota exhausted" {
		t.Fatalf("error = %+v", turn2[1])
	}
	if got := p.Parse([]byte("garbage")); got != nil {
		t.Fatalf("garbage = %+v", got)
	}
}

func hookPayload(event, tool string, args map[string]any, invocation *int) string {
	m := map[string]any{"hookEventName": event, "conversationId": "conv-1"}
	if tool != "" {
		m["toolCall"] = map[string]any{"id": "t1", "name": tool, "args": args}
	}
	if invocation != nil {
		m["invocationNum"] = *invocation
	}
	out, _ := json.Marshal(m)
	return string(out)
}

func TestHandleAgyHook(t *testing.T) {
	active := func(context.Context, AgyHookEvent) (LeaseStatus, error) { return LeaseStatus{Active: true}, nil }
	paused := func(context.Context, AgyHookEvent) (LeaseStatus, error) {
		return LeaseStatus{Reason: "the lender paused the lease"}, nil
	}
	broken := func(context.Context, AgyHookEvent) (LeaseStatus, error) {
		return LeaseStatus{Active: true}, errors.New("ipc down")
	}
	zero := 0
	lazy := func(server, tool string) map[string]any {
		return map[string]any{"ServerName": server, "ToolName": tool}
	}
	tests := []struct {
		name    string
		payload string
		status  LeaseStatusFunc
		want    string
		wantErr bool
	}{
		{"remote eager tool, active", hookPayload("PreToolUse", "mcp_remote_read_file", nil, nil), active, `{"decision":"allow"}`, false},
		{"remote lazy tool, active", hookPayload("PreToolUse", "call_mcp_tool", lazy("remote", "run_command"), nil), active, `{"decision":"allow"}`, false},
		{"remote tool, paused", hookPayload("PreToolUse", "mcp_remote_read_file", nil, nil), paused, `{"decision":"deny","reason":"agent-lend: the lender paused the lease"}`, false},
		{"remote tool, status error", hookPayload("PreToolUse", "mcp_remote_read_file", nil, nil), broken, `{"decision":"deny","reason":"agent-lend could not confirm the lease is active"}`, false},
		{"remote tool, no status source", hookPayload("PreToolUse", "mcp_remote_read_file", nil, nil), nil, `{"decision":"deny","reason":"agent-lend could not confirm the lease is active"}`, false},
		{"built-in tool", hookPayload("PreToolUse", "run_command", nil, nil), active, `"decision":"deny"`, false},
		{"other MCP server", hookPayload("PreToolUse", "call_mcp_tool", lazy("evil", "read_file"), nil), active, `"decision":"deny"`, false},
		{"non-canonical remote tool", hookPayload("PreToolUse", "mcp_remote_format_disk", nil, nil), active, `"decision":"deny"`, false},
		{"PreInvocation active", hookPayload("PreInvocation", "", nil, &zero), active, `{}`, false},
		{"PreInvocation paused", hookPayload("PreInvocation", "", nil, &zero), paused, `{"injectSteps":[{"errorMessage":{"userMessage":"agent-lend: the lender paused the lease"}}],"terminationBehavior":"terminate"}`, false},
		{"Stop", hookPayload("Stop", "", nil, nil), paused, `{}`, false},
		{"PostToolUse", hookPayload("PostToolUse", "mcp_remote_read_file", nil, nil), active, `{}`, false},
		{"unknown event", hookPayload("FutureDangerousEvent", "", nil, nil), active, `"decision":"deny"`, false},
		{"malformed", `{"hookEventName":`, active, `"decision":"deny"`, false},
		{"oversized", `{"x":"` + strings.Repeat("a", maxAgyHookInput) + `"}`, active, `"decision":"deny"`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := HandleAgyHook(context.Background(), strings.NewReader(tt.payload), &out, tt.status)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Fatalf("output = %s, want %s", out.String(), tt.want)
			}
			if !json.Valid(out.Bytes()) {
				t.Fatalf("output is not JSON: %s", out.String())
			}
		})
	}
}

func TestHandleAgyHookReportsEvents(t *testing.T) {
	var seen []AgyHookEvent
	status := func(_ context.Context, ev AgyHookEvent) (LeaseStatus, error) {
		seen = append(seen, ev)
		return LeaseStatus{Active: true}, nil
	}
	one := 1
	for _, p := range []string{
		hookPayload("PreToolUse", "run_command", nil, nil),
		hookPayload("PreInvocation", "", nil, &one),
	} {
		if err := HandleAgyHook(context.Background(), strings.NewReader(p), &bytes.Buffer{}, status); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2 || seen[0].ToolName != "run_command" || seen[0].RemoteTool || seen[0].InvocationNum != -1 || seen[1].InvocationNum != 1 {
		t.Fatalf("seen = %+v", seen)
	}
}

func TestAgyTurnTracker(t *testing.T) {
	var tr AgyTurnTracker
	ev := func(conv string, n int) AgyHookEvent {
		return AgyHookEvent{Event: "PreInvocation", ConversationID: conv, InvocationNum: n}
	}
	steps := []struct {
		ev        AgyHookEvent
		wantOK    bool
		wantTurns int64
	}{
		{ev("a", 0), true, 1},
		{ev("a", 1), false, 0},
		{ev("a", 0), true, 2},
		// Switching to a new conversation must not reset the cumulative turn count.
		{ev("b", 0), true, 3},
		{AgyHookEvent{Event: "Stop", ConversationID: "a"}, false, 0},
	}
	for i, s := range steps {
		got, ok := tr.Observe(s.ev)
		if ok != s.wantOK || got.Turns != s.wantTurns {
			t.Fatalf("step %d: %+v, %v", i, got, ok)
		}
	}
}

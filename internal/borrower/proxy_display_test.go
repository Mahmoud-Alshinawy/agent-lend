package borrower

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func boardAt(pct float64, resets time.Time) *StatusBoard {
	b := NewStatusBoard("alice", "codex")
	b.ApplyLeaseStatus(protocol.LeaseStatus{LeaseID: "l1", State: protocol.LeaseActive, FiveHourUtilization: pct, FiveHourResetsAt: &resets, FiveHourCapPct: 10})
	return b
}

func TestFormatStatusLine(t *testing.T) {
	now := time.Date(2026, 12, 12, 13, 18, 0, 0, time.Local)
	resets := time.Date(2026, 12, 12, 14, 30, 0, 0, time.Local)
	st := boardAt(42, resets).Get()
	if got, want := FormatStatusLine(st, now), "◈ BORROWED from alice · 5h 0.0%/10% · lender 5h 42% · resets 14:30"; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	st.Paused = true
	if got := FormatStatusLine(st, now); !strings.HasSuffix(got, "PAUSED · resumes 14:30 (in 1h 12m)") {
		t.Fatalf("paused = %q", got)
	}
	if got, want := FormatTitle(boardAt(42, resets).Get(), ""), "◈ BORROWED · codex · lender 5h 42%"; got != want {
		t.Fatalf("title = %q, want %q", got, want)
	}
	if got := FormatStatusLine(ProxyStatus{}, now); got != Badge {
		t.Fatalf("empty = %q", got)
	}
}

func TestStatusSanitizesLenderStrings(t *testing.T) {
	b := NewStatusBoard("ev\x1b]2;pwned\x07il\x1b[31m‮\nname", "claude\x1b[2J")
	b.ApplyPause(protocol.LeasePause{LeaseID: "l", Paused: true, Reason: "x\x1b]52;c;AAAA\x07y\r\nz"})
	st := b.Get()
	for _, s := range []string{FormatStatusLine(st, time.Now()), FormatTitle(st, "child\x07\x1b]2;t")} {
		for _, bad := range []string{"\x1b", "\x07", "\n", "\r", "‮"} {
			if strings.Contains(s, bad) {
				t.Errorf("%q contains %q", s, bad)
			}
		}
	}
}

func TestStatusLineDeadSocketPrintsBadge(t *testing.T) {
	// A listener that accepts and never answers, and a closed port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	_ = dead.Close()
	defer ln.Close()
	for _, addr := range []string{ln.Addr().String(), deadAddr, ""} {
		env := map[string]string{EnvStatusAddr: addr, EnvStatusKey: "k"}
		var out bytes.Buffer
		start := time.Now()
		if err := RunStatusLine(strings.NewReader(`{}`), &out, func(k string) string { return env[k] }); err != nil {
			t.Fatal(err)
		}
		if el := time.Since(start); el > 100*time.Millisecond {
			t.Errorf("addr %q took %v", addr, el)
		}
		if out.String() != Badge+"\n" {
			t.Errorf("addr %q: %q", addr, out.String())
		}
	}
}

// fakeAPILender answers StreamAPI streams like the lender would.
type fakeAPILender struct {
	mu   sync.Mutex
	seen []*http.Request
	resp func(w io.Writer, r *http.Request)
}

func (f *fakeAPILender) open(string) (net.Conn, error) {
	a, b := net.Pipe()
	go func() {
		defer b.Close()
		r, err := http.ReadRequest(bufio.NewReader(b))
		if err != nil {
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.mu.Lock()
		f.seen = append(f.seen, r)
		f.mu.Unlock()
		f.resp(b, r)
	}()
	return a, nil
}

func startTestProxy(t *testing.T, f *fakeAPILender, board *StatusBoard) *LocalProxy {
	t.Helper()
	p, err := StartLocalProxy(LocalProxyOptions{LeaseID: "l1", Wire: proxypolicy.WireAnthropic, Board: board, open: f.open})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestAPIProxyAuthAndForwarding(t *testing.T) {
	f := &fakeAPILender{resp: func(w io.Writer, r *http.Request) {
		_, _ = io.WriteString(w, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nX-Agent-Lend-Wire: anthropic\r\nConnection: close\r\n\r\n"+
			`{"usage":{"input_tokens":5,"output_tokens":6}}`)
	}}
	board := boardAt(42, time.Now().Add(time.Hour))
	p := startTestProxy(t, f, board)

	post := func(auth string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, p.URL()+"/v1/messages?beta=true", strings.NewReader(`{"model":"m"}`))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, bad := range []string{"", "wrong", p.Secret() + "x"} {
		resp := post(bad)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q: status %d", bad, resp.StatusCode)
		}
	}
	if len(f.seen) != 0 {
		t.Fatalf("unauthorized requests reached the lender: %d", len(f.seen))
	}
	resp := post(p.Secret())
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "input_tokens") {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Agent-Lend-Wire") != "" {
		t.Error("internal header reached the agent")
	}
	f.mu.Lock()
	r := f.seen[0]
	f.mu.Unlock()
	if r.URL.RequestURI() != "/v1/messages?beta=true" || r.Method != http.MethodPost {
		t.Errorf("forwarded %s %s", r.Method, r.URL.RequestURI())
	}
	var raw bytes.Buffer
	_ = r.Header.Write(&raw)
	if strings.Contains(raw.String(), p.Secret()) || r.Header.Get("Authorization") != "" {
		t.Errorf("proxy secret forwarded to the lender: %s", raw.String())
	}
	if s := p.Stats(); s.Requests != 1 || s.InputTokens != 5 || s.OutputTokens != 6 || s.Refused != 3 {
		t.Errorf("stats = %+v", s)
	}

	// Status endpoint needs the status key, not the API secret.
	st, err := FetchStatus(p.Addr(), p.StatusKey(), time.Second)
	if err != nil || st.Lender != "alice" || st.FiveHourPct != 42 {
		t.Fatalf("FetchStatus = %+v, %v", st, err)
	}
	if _, err := FetchStatus(p.Addr(), p.Secret(), time.Second); err == nil {
		t.Error("status served with the wrong key")
	}
	var out bytes.Buffer
	env := map[string]string{EnvStatusAddr: p.Addr(), EnvStatusKey: p.StatusKey()}
	_ = RunStatusLine(strings.NewReader("{}"), &out, func(k string) string { return env[k] })
	if !strings.HasPrefix(out.String(), "◈ BORROWED from alice · 5h 0.0%/10%") {
		t.Errorf("status line = %q", out.String())
	}
	if runtime.GOOS != "windows" {
		env[EnvChainStatusLine] = "cat >/dev/null; echo mine"
		out.Reset()
		_ = RunStatusLine(strings.NewReader("{}"), &out, func(k string) string { return env[k] })
		if !strings.HasSuffix(strings.TrimSpace(out.String()), " │ mine") {
			t.Errorf("chained status line = %q", out.String())
		}
	}
}

func TestAPIProxyReserveRefusal(t *testing.T) {
	resets := time.Now().Add(72 * time.Minute).Truncate(time.Second)
	f := &fakeAPILender{resp: func(w io.Writer, r *http.Request) {
		body := `{"type":"error","error":{"type":"rate_limit_error","message":"lender text"}}`
		_, _ = io.WriteString(w, "HTTP/1.1 429 Too Many Requests\r\nContent-Type: application/json\r\nX-Agent-Lend-Refusal: reserve\r\nX-Agent-Lend-Resets-At: "+
			strconvItoa(resets.Unix())+"\r\nRetry-After: 4320\r\nConnection: close\r\nContent-Length: "+strconvItoa(int64(len(body)))+"\r\n\r\n"+body)
	}}
	board := boardAt(90, resets)
	p := startTestProxy(t, f, board)
	req, _ := http.NewRequest(http.MethodPost, p.URL()+"/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("X-Api-Key", p.Secret())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var e struct {
		Error struct{ Message string } `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	want := "agent-lend: lender's 5h window is at its reserve; resumes at " + resets.Local().Format("15:04")
	if resp.StatusCode != 429 || !strings.HasPrefix(e.Error.Message, want) {
		t.Fatalf("status %d message %q", resp.StatusCode, e.Error.Message)
	}
	if !board.Get().Paused {
		t.Error("board not paused by the refusal")
	}
}

func strconvItoa(n int64) string { return itoa(n) }

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func TestVTFilter(t *testing.T) {
	var redraws int
	f := &vtFilter{barRow: 24, title: func(c string) string { return "B · " + c }, redraw: func() { redraws++ }}
	in := "plain \x1b[1;24r\x1b[5;30r\x1b[r\x1b]0;child title\x07\x1b]2;two\x1b\\\x1b[?1049h\x1b[2J\x1bc\x1bP+q\x1b\\done"
	// Feed one byte at a time: split sequences must still be handled.
	var out []byte
	for i := 0; i < len(in); i++ {
		out = f.Process(out, []byte{in[i]})
	}
	got := string(out)
	for _, want := range []string{"plain ", "\x1b[1;23r", "\x1b[5;23r", "\x1b]2;B · child title\x07", "\x1b]2;B · two\x1b\\", "\x1b[?1049h\x1b7\x1b[1;23r\x1b8", "\x1bc\x1b7\x1b[1;23r\x1b8", "\x1bP+q\x1b\\", "done"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "\x1b[1;24r") || strings.Contains(got, "\x1b[r") {
		t.Errorf("region reaching the bar row passed through: %q", got)
	}
	if redraws < 3 {
		t.Errorf("redraws = %d", redraws)
	}
	if f.childTitle != "two" {
		t.Errorf("childTitle = %q", f.childTitle)
	}
	// Plain text and unrelated sequences are untouched, whatever the chunking.
	g := &vtFilter{barRow: 10}
	text := "héllo \x1b[31mred\x1b[0m \x1b[?25l\x1b[3;4H\x1b(B ok"
	if got := string(g.Process(nil, []byte(text))); got != text {
		t.Errorf("passthrough = %q", got)
	}
}

func FuzzVTFilter(f *testing.F) {
	f.Add([]byte("\x1b[1;99r\x1b]0;x\x07\x1b[?1049h"))
	f.Fuzz(func(t *testing.T, b []byte) {
		v := &vtFilter{barRow: 20, title: func(c string) string { return c }, redraw: func() {}}
		out := v.Process(nil, b)
		if bytes.Contains(out, []byte("\x1b[1;20r")) {
			t.Fatalf("bar row inside region: %q", out)
		}
	})
}

// fakeTerm is a Terminal backed by vtScreen.
type fakeTerm struct {
	mu         sync.Mutex
	scr        *vtScreen
	cols, rows uint16
	raw        bool
	restored   bool
	resize     chan struct{}
	in         *io.PipeReader
}

func newFakeTerm(cols, rows int) *fakeTerm {
	r, _ := io.Pipe()
	return &fakeTerm{scr: newVTScreen(cols, rows), cols: uint16(cols), rows: uint16(rows), resize: make(chan struct{}, 1), in: r}
}

func (f *fakeTerm) Read(p []byte) (int, error) { return f.in.Read(p) }
func (f *fakeTerm) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scr.Write(p)
}
func (f *fakeTerm) IsTerminal() bool { return true }
func (f *fakeTerm) Size() (uint16, uint16) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cols, f.rows
}
func (f *fakeTerm) MakeRaw() (func() error, error) {
	f.raw = true
	return func() error { f.restored = true; return nil }, nil
}
func (f *fakeTerm) Resizes(ctx context.Context) <-chan struct{} {
	out := make(chan struct{})
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case <-f.resize:
				out <- struct{}{}
			}
		}
	}()
	return out
}
func (f *fakeTerm) Env(string) string { return "" }

func (f *fakeTerm) row(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scr.Row(i)
}

func (f *fakeTerm) setSize(cols, rows int) {
	f.mu.Lock()
	f.cols, f.rows = uint16(cols), uint16(rows)
	old := f.scr
	f.scr = newVTScreen(cols, rows)
	f.scr.title, f.scr.titleStack = old.title, old.titleStack
	f.mu.Unlock()
	f.resize <- struct{}{}
}

// fakePTY is a child whose output the test writes.
type fakePTY struct {
	out   *io.PipeReader
	outW  *io.PipeWriter
	mu    sync.Mutex
	sizes [][2]int
	exit  chan int
}

func (p *fakePTY) Read(b []byte) (int, error)  { return p.out.Read(b) }
func (p *fakePTY) Write(b []byte) (int, error) { return len(b), nil }
func (p *fakePTY) Resize(c, r int) error {
	p.mu.Lock()
	p.sizes = append(p.sizes, [2]int{c, r})
	p.mu.Unlock()
	return nil
}
func (p *fakePTY) Wait() (int, error) {
	code := <-p.exit
	_ = p.outW.Close()
	return code, nil
}
func (p *fakePTY) Kill() error  { return nil }
func (p *fakePTY) Close() error { return p.out.Close() }

func withFakePTY(t *testing.T) *fakePTY {
	r, w := io.Pipe()
	p := &fakePTY{out: r, outW: w, exit: make(chan int, 1)}
	old := startPTY
	startPTY = func(_ string, _, _ []string, _ string, cols, rows int) (childPTY, error) {
		p.Resize(cols, rows)
		return p, nil
	}
	t.Cleanup(func() { startPTY = old })
	return p
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestBarSurvivesChildOutput(t *testing.T) {
	term := newFakeTerm(60, 10)
	child := withFakePTY(t)
	board := boardAt(42, time.Now().Add(time.Hour))
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := RunWrapped(context.Background(), WrapOptions{Term: term, Spec: LaunchSpec{Path: "x"}, Board: board, Bar: true, Debounce: 5 * time.Millisecond})
		done <- result{code, err}
	}()
	bar := func() string { return term.row(9) }
	hasBar := func() bool {
		return strings.HasPrefix(strings.TrimSpace(bar()), "◈ BORROWED from alice · 5h 0.0%/10%")
	}
	waitFor(t, "initial bar", hasBar)
	child.mu.Lock()
	if child.sizes[0] != [2]int{60, 9} {
		t.Errorf("child size = %v, want 60x9", child.sizes[0])
	}
	child.mu.Unlock()

	// 30 lines scroll inside the region; the bar stays.
	for i := 0; i < 30; i++ {
		_, _ = io.WriteString(child.outW, "line "+itoa(int64(i))+"\r\n")
	}
	waitFor(t, "scrolled output", func() bool { return strings.HasPrefix(term.row(7), "line 29") })
	if !hasBar() {
		t.Fatalf("bar lost after scrolling: %q", bar())
	}
	// The child resets the region to the full screen and scrolls again.
	_, _ = io.WriteString(child.outW, "\x1b[r\x1b[9;1H")
	for i := 0; i < 5; i++ {
		_, _ = io.WriteString(child.outW, "more\r\n")
	}
	time.Sleep(20 * time.Millisecond)
	if !hasBar() {
		t.Fatalf("bar lost after region reset: %q", bar())
	}
	// Alternate screen + clear: the bar is redrawn on the new screen.
	_, _ = io.WriteString(child.outW, "\x1b[?1049h\x1b[2J\x1b[Hfull screen app")
	waitFor(t, "bar on the alternate screen", func() bool { return hasBar() && term.row(0) == "full screen app" })
	// A quota update redraws the bar and retitles the window.
	board.ApplyLeaseStatus(protocol.LeaseStatus{LeaseID: "l1", State: protocol.LeaseActive, FiveHourUtilization: 50})
	waitFor(t, "updated bar", func() bool { return strings.Contains(bar(), "5h 50%") })
	waitFor(t, "updated title", func() bool {
		term.mu.Lock()
		defer term.mu.Unlock()
		return strings.Contains(term.scr.title, "5h 50%")
	})
	// Resize: the child gets rows-1 and the bar moves to the new last row.
	term.setSize(70, 12)
	waitFor(t, "resized child", func() bool {
		child.mu.Lock()
		defer child.mu.Unlock()
		return child.sizes[len(child.sizes)-1] == [2]int{70, 11}
	})
	waitFor(t, "bar after resize", func() bool { return strings.Contains(term.row(11), "BORROWED") })

	child.exit <- 3
	res := <-done
	if res.err != nil || res.code != 3 {
		t.Fatalf("RunWrapped = %d, %v", res.code, res.err)
	}
	// Terminal restored: raw mode off, region reset, main screen, title
	// popped, bar row cleared.
	term.mu.Lock()
	defer term.mu.Unlock()
	s := term.scr
	if !term.restored || s.alt || s.top != 0 || s.bot != s.rows-1 || s.title != "" || len(s.titleStack) != 0 {
		t.Errorf("not restored: restored=%v alt=%v region=%d..%d title=%q stack=%v", term.restored, s.alt, s.top, s.bot, s.title, s.titleStack)
	}
	if strings.Contains(s.Row(11), "BORROWED") {
		t.Errorf("bar left on screen: %q", s.Row(11))
	}
}

func TestWrapWithoutBarKeepsFullHeight(t *testing.T) {
	term := newFakeTerm(40, 8)
	child := withFakePTY(t)
	done := make(chan struct{})
	go func() {
		_, _ = RunWrapped(context.Background(), WrapOptions{Term: term, Spec: LaunchSpec{Path: "x"}, Board: boardAt(1, time.Now()), Debounce: time.Millisecond})
		close(done)
	}()
	waitFor(t, "start", func() bool { child.mu.Lock(); defer child.mu.Unlock(); return len(child.sizes) > 0 })
	_, _ = io.WriteString(child.outW, "\x1b]0;mine\x07hi")
	waitFor(t, "title", func() bool {
		term.mu.Lock()
		defer term.mu.Unlock()
		return term.scr.title == "◈ BORROWED · codex · lender 5h 1% · mine"
	})
	child.exit <- 0
	<-done
	if child.sizes[0] != [2]int{40, 8} {
		t.Errorf("child size = %v", child.sizes[0])
	}
	if strings.Contains(term.row(7), "BORROWED") {
		t.Error("bar drawn with Bar off")
	}
}

func TestBuildLaunchNeverWritesConfig(t *testing.T) {
	home := t.TempDir()
	old := lookPath
	lookPath = func(name string) (string, error) {
		if name == "missing" {
			return "", errors.New("not found")
		}
		return "/usr/bin/" + name, nil
	}
	t.Cleanup(func() { lookPath = old })
	base := []string{"HOME=" + home, "PATH=/usr/bin", "ANTHROPIC_API_KEY=borrower-key", "ANTHROPIC_BASE_URL=https://other", "ANTHROPIC_DEFAULT_OPUS_MODEL=x",
		`OPENCODE_CONFIG_CONTENT={"theme":"dark","provider":{"deepseek":{"options":{"timeout":5}}}}`}
	p := LaunchParams{ProxyURL: "http://127.0.0.1:5555", Secret: "al-secret", StatusAddr: "127.0.0.1:5555", StatusKey: "sk", SelfExe: "/bin/agent-lend",
		LenderName: "alice", Cwd: home, BaseEnv: base, AllowedModels: []string{"claude-sonnet-4-5", "claude-haiku-4-5"}}

	p.Agent = "claude"
	p.StatusLine = StatusLineDecision{Inject: true}
	spec, err := BuildLaunch(p)
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(spec.Env, "\n")
	for _, want := range []string{"ANTHROPIC_BASE_URL=http://127.0.0.1:5555", "ANTHROPIC_AUTH_TOKEN=al-secret", "ANTHROPIC_MODEL=claude-sonnet-4-5", "ANTHROPIC_SMALL_FAST_MODEL=claude-haiku-4-5", "CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1"} {
		if !strings.Contains(env, want) {
			t.Errorf("claude env missing %s", want)
		}
	}
	for _, bad := range []string{"borrower-key", "https://other", "ANTHROPIC_DEFAULT_OPUS_MODEL"} {
		if strings.Contains(env, bad) {
			t.Errorf("claude env keeps %s", bad)
		}
	}
	if len(spec.Args) < 2 || spec.Args[0] != "--settings" || !strings.Contains(spec.Args[1], "_statusline") || !spec.NativeStatus {
		t.Errorf("claude args = %v", spec.Args)
	}

	p.Agent, p.AllowedModels, p.StatusLine, p.AgentArgs = "codex", nil, StatusLineDecision{}, []string{"--yolo"}
	spec, err = BuildLaunch(p)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(spec.Args, " ")
	for _, want := range []string{"model_provider=agentlend", `model_providers.agentlend.base_url="http://127.0.0.1:5555"`, `env_key="AGENT_LEND_PROXY_TOKEN"`, "--yolo"} {
		if !strings.Contains(args, want) {
			t.Errorf("codex args missing %s: %s", want, args)
		}
	}
	if envValue(spec.Env, EnvProxyToken) != "al-secret" {
		t.Error("codex token env missing")
	}

	p.Agent, p.Provider, p.AgentArgs = "opencode", "deepseek", nil
	spec, err = BuildLaunch(p)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(envValue(spec.Env, "OPENCODE_CONFIG_CONTENT")), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg["enabled_providers"].([]any); len(got) != 1 || got[0] != "deepseek" {
		t.Fatal(got)
	}
	opts := cfg["provider"].(map[string]any)["deepseek"].(map[string]any)["options"].(map[string]any)
	if opts["baseURL"] != "http://127.0.0.1:5555" || opts["apiKey"] != "al-secret" || opts["timeout"] != float64(5) || cfg["theme"] != "dark" {
		t.Errorf("opencode config = %v", cfg)
	}
	if len(spec.Args) == 0 || spec.Args[0] != "--standalone" {
		t.Errorf("opencode args = %v", spec.Args)
	}

	p.Agent = "missing"
	if _, err := FindAgentCLI("missing"); !errors.Is(err, ErrAgentNotInstalled) {
		t.Errorf("FindAgentCLI = %v", err)
	}

	// Nothing was written under the borrower's home.
	var files []string
	_ = filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
		if path != home {
			files = append(files, path)
		}
		return nil
	})
	if len(files) != 0 {
		t.Errorf("files written: %v", files)
	}
}

func TestProxyStatusLeaseWindows(t *testing.T) {
	b := NewStatusBoard("lender", "codex")
	now := time.Now()
	s := protocol.LeaseStatus{State: protocol.LeaseActive, FiveHourCapPct: 30, WeeklyCapPct: 20}
	b.ApplyLeaseStatus(s)
	if got := FormatStatusLine(b.Get(), now); !strings.Contains(got, "5h pending/30% · wk pending/20%") {
		t.Fatal(got)
	}
	s.FiveHourKnown = true
	s.WeeklyKnown = true
	s.FiveHourUtilization = 39
	s.UsedFiveHourPct = 2
	s.UsedWeeklyPct = .5
	b.ApplyLeaseStatus(s)
	if got := FormatStatusLine(b.Get(), now); !strings.Contains(got, "5h 2.0%/30% · wk 0.5%/20% · lender 5h 39%") {
		t.Fatal(got)
	}
}

func TestWeeklyOnlyCodexBar(t *testing.T) {
	st := ProxyStatus{Agent: "codex", WeeklyCapPct: 10}
	if got := FormatStatusLine(st, time.Now()); strings.Contains(got, "5h") || !strings.Contains(got, "wk pending/10%") {
		t.Fatal(got)
	}
	st.HaveWeekly, st.UsedWeeklyPct = true, 1.4
	if got := FormatStatusLine(st, time.Now()); strings.Contains(got, "5h") || !strings.Contains(got, "est. · wk 1.4%/10%") {
		t.Fatal(got)
	}
}

func TestPauseWithoutResetShowsNoResumeTime(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Hour)
	b := NewStatusBoard("friend", "claude")
	b.ApplyLeaseStatus(protocol.LeaseStatus{State: protocol.LeaseActive, FiveHourKnown: true, FiveHourResetsAt: &reset})
	b.ApplyPause(protocol.LeasePause{Paused: true, Reason: "the lender's Claude plan has started using paid credits, which are not lent"})
	if line := FormatStatusLine(b.Get(), now); !strings.Contains(line, "started using paid credits") || strings.Contains(line, "resumes") {
		t.Errorf("status line = %q", line)
	}
}

func TestReconnectingIsShown(t *testing.T) {
	for _, agent := range []string{"claude", "opencode", "agy"} {
		b := NewStatusBoard("lender", agent)
		st := protocol.LeaseStatus{State: protocol.LeaseActive}
		if agent != "claude" {
			st.Balance = protocol.Balance{Version: protocol.USDVersion, Limit: proxypolicy.Cent * 100}
		}
		b.ApplyLeaseStatus(st)
		shown := func() []bool {
			s := b.Get()
			out := []bool{strings.Contains(FormatStatusLine(s, time.Now()), reconnecting), strings.Contains(FormatTitle(s, ""), reconnecting)}
			if agent != "claude" {
				out = append(out, strings.Contains(usdBar(s, 200), reconnecting), strings.Contains(usdBar(s, 60), reconnecting))
			}
			return out
		}
		for _, step := range []struct {
			name string
			do   func()
			want bool
		}{
			{"connected", func() {}, false},
			{"dropped", func() { b.ApplyConnection(false) }, true},
			{"back", func() { b.ApplyConnection(true) }, false},
			{"dropped again", func() { b.ApplyConnection(false) }, true},
			{"over", func() { b.ApplyRevoke("revoked") }, false},
		} {
			step.do()
			for i, got := range shown() {
				if got != step.want {
					t.Errorf("%s %s: display %d shows reconnecting = %v", agent, step.name, i, got)
				}
			}
		}
	}
}

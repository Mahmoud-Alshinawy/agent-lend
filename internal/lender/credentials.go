package lender

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// Proxy-mode credential refresh policy. The lender never refreshes OAuth
// tokens itself: it asks the agent's own CLI, which owns the credential
// store's locking and format, to do it.
const (
	// claudeRefreshWindow: `claude auth status` refreshes only when the
	// access token has 5 minutes or less left, so we ask at 4.
	claudeRefreshWindow = 4 * time.Minute
	// codexRefreshWindow: Codex access tokens last about 10 days.
	codexRefreshWindow = 24 * time.Hour
	// refreshMinInterval rate-limits refresh attempts per agent.
	refreshMinInterval = time.Minute
	// refreshTimeout bounds one refresh command; its process tree is killed.
	refreshTimeout = 30 * time.Second
	// openCodeKeyTTL caches an exported OpenCode API key.
	openCodeKeyTTL = 60 * time.Second
)

var errNoCredentials = errors.New("the lender is not signed in")

// upstreamCreds are the headers the lender injects and the values that must
// never reach the borrower.
type upstreamCreds struct {
	headers   map[string]string
	secrets   []string
	expiresAt time.Time
	plan      string // Claude; see claudeOAuth.Plan
}

// refreshCmd is a fixed refresh command. It never carries borrower input.
type refreshCmd struct {
	name  string
	args  []string
	stdin []byte
	// doneMarker ends the command early once stdout contains it.
	doneMarker string
}

// credStore reads the lender's agent credentials fresh for each request and
// triggers the agent CLI's own refresh when they are about to expire.
type credStore struct {
	claudeDir   string
	codexHome   string
	claudeBin   string
	codexBin    string
	opencodeBin string
	goos        string
	env         []string
	now         func() time.Time
	readFile    func(string) ([]byte, error)
	run         func(ctx context.Context, cmd refreshCmd) ([]byte, error)
	logf        func(string, ...any)
	fallbackID  string

	mu          sync.Mutex
	lastRefresh map[string]time.Time
	inflight    map[string]chan struct{}
	ocKeys      map[string]ocKey
}

type ocKey struct {
	key string
	at  time.Time
}

func newCredStore(claudeDir, claudeBin, codexBin, opencodeBin, fallbackSeed string, logf func(string, ...any)) *credStore {
	home, _ := os.UserHomeDir()
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" && claudeDir == "" {
		claudeDir = v
	}
	if claudeDir == "" && home != "" {
		claudeDir = filepath.Join(home, ".claude")
	}
	codexHome := os.Getenv("CODEX_HOME")
	if codexHome == "" && home != "" {
		codexHome = filepath.Join(home, ".codex")
	}
	sum := sha256.Sum256([]byte("agent-lend proxy identity|" + fallbackSeed))
	return &credStore{
		claudeDir:   claudeDir,
		codexHome:   codexHome,
		claudeBin:   orDefault(claudeBin, "claude"),
		codexBin:    orDefault(codexBin, "codex"),
		opencodeBin: orDefault(opencodeBin, "opencode"),
		goos:        runtime.GOOS,
		env:         os.Environ(),
		now:         time.Now,
		readFile:    os.ReadFile,
		run:         nil,
		logf:        logf,
		fallbackID:  hex.EncodeToString(sum[:]),
		lastRefresh: map[string]time.Time{},
		inflight:    map[string]chan struct{}{},
		ocKeys:      map[string]ocKey{},
	}
}

func orDefault(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return s
}

// get returns the credentials for an upstream, refreshing first when the
// token is about to expire.
func (c *credStore) get(ctx context.Context, up proxypolicy.Upstream) (upstreamCreds, error) {
	switch up.Agent {
	case "claude":
		cr, err := c.claude()
		if err == nil && cr.expiresAt.Sub(c.now()) <= claudeRefreshWindow {
			if c.refresh(ctx, "claude") {
				cr, err = c.claude()
			}
		}
		return cr, err
	case "codex":
		cr, err := c.codex()
		if err == nil && !cr.expiresAt.IsZero() && cr.expiresAt.Sub(c.now()) <= codexRefreshWindow {
			if c.refresh(ctx, "codex") {
				cr, err = c.codex()
			}
		}
		return cr, err
	case "opencode", openCodeGo:
		return c.opencode(ctx, up)
	}
	return upstreamCreds{}, fmt.Errorf("no credentials for agent %q", up.Agent)
}

// claudeOAuth is the claudeAiOauth object of Claude Code's credentials.
type claudeOAuth struct {
	AccessToken string `json:"accessToken"`
	ExpiresAt   int64  `json:"expiresAt"`
	AccountUUID string `json:"accountUuid"`
	// Plan is "pro", "max", "team" and so on. Older logins may lack it.
	Plan string `json:"subscriptionType"`
}

func (c *credStore) claudeOAuth() (claudeOAuth, error) {
	raw, err := c.readFile(filepath.Join(c.claudeDir, ".credentials.json"))
	if err != nil && c.goos == "darwin" {
		raw, err = c.keychain()
	}
	if err != nil {
		return claudeOAuth{}, errNoCredentials
	}
	defer wipeBytes(raw)
	var doc struct {
		OAuth claudeOAuth `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.OAuth.AccessToken == "" {
		return claudeOAuth{}, errNoCredentials
	}
	return doc.OAuth, nil
}

// claudePlan names the lender's Claude plan, or "" when unknown.
func (c *credStore) claudePlan() string {
	o, _ := c.claudeOAuth()
	return o.Plan
}

func (c *credStore) claude() (upstreamCreds, error) {
	o, err := c.claudeOAuth()
	if err != nil {
		return upstreamCreds{}, err
	}
	return upstreamCreds{
		headers:   map[string]string{"Authorization": "Bearer " + o.AccessToken},
		secrets:   []string{o.AccessToken},
		expiresAt: time.UnixMilli(o.ExpiresAt),
		plan:      o.Plan,
	}, nil
}

// keychain reads Claude Code's macOS Keychain item, read-only.
func (c *credStore) keychain() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "security", "find-generic-password", "-s", "Claude Code-credentials", "-w").Output()
	if err != nil {
		return nil, err
	}
	return bytes.TrimSpace(out), nil
}

func (c *credStore) codex() (upstreamCreds, error) {
	raw, err := c.readFile(filepath.Join(c.codexHome, "auth.json"))
	if err != nil {
		return upstreamCreds{}, errNoCredentials
	}
	defer wipeBytes(raw)
	var doc struct {
		Tokens *struct {
			AccessToken string `json:"access_token"`
			AccountID   string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Tokens == nil || doc.Tokens.AccessToken == "" {
		return upstreamCreds{}, fmt.Errorf("%w with a ChatGPT plan (codex login)", errNoCredentials)
	}
	h := map[string]string{"Authorization": "Bearer " + doc.Tokens.AccessToken}
	if doc.Tokens.AccountID != "" {
		h["Chatgpt-Account-Id"] = doc.Tokens.AccountID
	}
	return upstreamCreds{headers: h, secrets: []string{doc.Tokens.AccessToken}, expiresAt: jwtExpiry(doc.Tokens.AccessToken)}, nil
}

// planName names the lender's plan with agent, or "" when unknown.
func (c *credStore) planName(agent string) string {
	if agent == "claude" {
		return c.claudePlan()
	}
	cr, err := c.codex()
	if err != nil {
		return ""
	}
	return jwtPlan(cr.secrets[0])
}

// jwtPlan reads the ChatGPT plan from an access token without verifying it.
func jwtPlan(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var p struct {
		Auth struct {
			Plan string `json:"chatgpt_plan_type"`
		} `json:"https://api.openai.com/auth"`
	}
	_ = json.Unmarshal(b, &p)
	return p.Auth.Plan
}

// jwtExpiry reads exp from a JWT payload without verifying it.
func jwtExpiry(tok string) time.Time {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return time.Time{}
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}
	}
	var p struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(b, &p) != nil || p.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(p.Exp, 0)
}

func (c *credStore) opencode(ctx context.Context, up proxypolicy.Upstream) (upstreamCreds, error) {
	if up.Agent == openCodeGo {
		// Go approvals pin a lender account. Check the active key again on
		// each generation so cached credentials cannot mask a rotation.
		key, err := c.exportOpenCodeKey(ctx, openCodeGoIntegration)
		if err != nil {
			return upstreamCreds{}, err
		}
		return openCodeKeyCreds(up.Wire, key), nil
	}
	provider := up.Provider
	c.mu.Lock()
	k, ok := c.ocKeys[provider]
	c.mu.Unlock()
	if !ok || c.now().Sub(k.at) > openCodeKeyTTL {
		key, err := c.exportOpenCodeKey(ctx, provider)
		if err != nil {
			return upstreamCreds{}, err
		}
		k = ocKey{key: key, at: c.now()}
		c.mu.Lock()
		c.ocKeys[provider] = k
		c.mu.Unlock()
	}
	return openCodeKeyCreds(up.Wire, k.key), nil
}

func openCodeKeyCreds(wire proxypolicy.Wire, key string) upstreamCreds {
	h := map[string]string{"Authorization": "Bearer " + key}
	if wire == proxypolicy.WireAnthropic {
		h = map[string]string{"X-Api-Key": key}
	}
	return upstreamCreds{headers: h, secrets: []string{key}}
}

func (c *credStore) exportOpenCodeKey(ctx context.Context, provider string) (string, error) {
	if c.run == nil {
		return "", errNoCredentials
	}
	raw, err := c.run(ctx, refreshCmd{name: c.opencodeBin, args: []string{"auth", "export", provider, "--standalone"}})
	defer wipeBytes(raw)
	if err != nil {
		return "", fmt.Errorf("read the lender's OpenCode %s key: %w", provider, err)
	}
	var entries []struct {
		IntegrationID string `json:"integrationID"`
		Active        bool   `json:"active"`
		Value         struct {
			Type string `json:"type"`
			Key  string `json:"key"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return "", errors.New("OpenCode printed credentials agent-lend can't read")
	}
	key := ""
	for _, e := range entries {
		if e.IntegrationID != provider || e.Value.Type != "key" || e.Value.Key == "" {
			continue
		}
		if key == "" || e.Active {
			key = e.Value.Key
		}
	}
	if key == "" {
		return "", fmt.Errorf("the lender has no OpenCode API key for %s", provider)
	}
	return key, nil
}

// refresh asks the agent's CLI to refresh its login. At most one refresh
// per agent runs at a time and at most one starts per minute; concurrent
// callers wait for the running one. It reports whether a refresh ran (or
// finished while the caller waited).
func (c *credStore) refresh(ctx context.Context, agent string) bool {
	c.mu.Lock()
	if ch, ok := c.inflight[agent]; ok {
		c.mu.Unlock()
		select {
		case <-ch:
			return true
		case <-ctx.Done():
			return false
		}
	}
	if last, ok := c.lastRefresh[agent]; ok && c.now().Sub(last) < refreshMinInterval {
		c.mu.Unlock()
		return false
	}
	if c.run == nil {
		c.mu.Unlock()
		return false
	}
	ch := make(chan struct{})
	c.inflight[agent] = ch
	c.lastRefresh[agent] = c.now()
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.inflight, agent)
		c.mu.Unlock()
		close(ch)
	}()

	var cmd refreshCmd
	switch agent {
	case "claude":
		cmd = refreshCmd{name: c.claudeBin, args: []string{"auth", "status", "--json"}}
	case "codex":
		// account/read with refreshToken asks Codex's own auth manager to
		// refresh; it spends no model quota.
		cmd = refreshCmd{
			name: c.codexBin,
			args: []string{"app-server"},
			stdin: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"agent-lend","version":"1"}}}` + "\n" +
				`{"jsonrpc":"2.0","method":"initialized"}` + "\n" +
				`{"jsonrpc":"2.0","id":2,"method":"account/read","params":{"refreshToken":true}}` + "\n"),
			doneMarker: `"id":2`,
		}
	default:
		return false
	}
	// Detached from the borrower's request: a borrower hanging up must not
	// kill a refresh half-way.
	rctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
	defer cancel()
	if _, err := c.run(rctx, cmd); err != nil && c.logf != nil {
		c.logf("proxy: %s login refresh failed: %v", agent, err)
	}
	// `claude auth status --json` checks auth without renewing an already-expired
	// OAuth token in newer Claude Code builds. Fall back to a minimal headless
	// Haiku turn so Claude Code runs its own OAuth refresh flow automatically.
	if agent == "claude" {
		if o, err := c.claudeOAuth(); err == nil && o.ExpiresAt > 0 && !time.UnixMilli(o.ExpiresAt).After(c.now()) {
			fctx, fcancel := context.WithTimeout(context.Background(), refreshTimeout)
			defer fcancel()
			fallback := refreshCmd{
				name: c.claudeBin,
				args: []string{"-p", "--model", "haiku", "--no-session-persistence", "--tools", "", "."},
			}
			if _, err := c.run(fctx, fallback); err != nil && c.logf != nil {
				c.logf("proxy: claude fallback login refresh failed: %v", err)
			}
		}
	}
	return true
}

// identity returns the lender's own identifiers used to replace borrower
// identifiers. Real values from the lender's agent state are preferred so
// proxied traffic looks like the lender's own; a stable derived value is
// the fallback.
func (c *credStore) identity() proxypolicy.Identity {
	id := proxypolicy.Identity{ClaudeDeviceID: c.fallbackID, CodexInstallationID: uuidFromHex(c.fallbackID)}
	var cj struct {
		UserID       string `json:"userID"`
		OAuthAccount struct {
			AccountUUID string `json:"accountUuid"`
		} `json:"oauthAccount"`
	}
	for _, p := range c.claudeStatePaths() {
		if raw, err := c.readFile(p); err == nil && json.Unmarshal(raw, &cj) == nil {
			break
		}
	}
	if len(cj.UserID) == 64 {
		id.ClaudeDeviceID = cj.UserID
	}
	id.ClaudeAccountUUID = cj.OAuthAccount.AccountUUID
	if o, err := c.claudeOAuth(); err == nil && o.AccountUUID != "" {
		id.ClaudeAccountUUID = o.AccountUUID
	}
	if raw, err := c.readFile(filepath.Join(c.codexHome, "installation_id")); err == nil {
		if v := strings.TrimSpace(string(raw)); len(v) == 36 {
			id.CodexInstallationID = v
		}
	}
	return id
}

func (c *credStore) claudeStatePaths() []string {
	var out []string
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		out = append(out, filepath.Join(v, ".claude.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".claude.json"))
	}
	return out
}

func uuidFromHex(h string) string {
	if len(h) < 32 {
		h += strings.Repeat("0", 32-len(h))
	}
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// runRefreshCmd runs a fixed lender command under the lender's own
// environment with a hard timeout, and kills its whole process tree when
// it ends early, times out, or reports doneMarker.
func runRefreshCmd(env []string) func(ctx context.Context, rc refreshCmd) ([]byte, error) {
	return func(ctx context.Context, rc refreshCmd) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
		defer cancel()
		path, err := platform.AgentPath(rc.name)
		if err != nil {
			return nil, err
		}
		cmd := exec.Command(path, rc.args...)
		platform.BackgroundCommand(cmd)
		cmd.Env = platform.AgentEnv(env)
		cmd.Stdin = bytes.NewReader(rc.stdin)
		var input *io.PipeWriter
		if rc.doneMarker != "" {
			// Keep stdin open so the app-server stays up until it answers.
			pr, pw := io.Pipe()
			defer pr.Close()
			defer pw.Close()
			input = pw
			cmd.Stdin = pr
			go func() { _, _ = pw.Write(rc.stdin) }()
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		cmd.Stderr = io.Discard
		tree, err := platform.StartProcessTree(cmd)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tree.Close() }()
		done := make(chan struct{})
		var out bytes.Buffer
		marker := false
		go func() {
			defer close(done)
			sc := bufio.NewScanner(stdout)
			sc.Buffer(make([]byte, 64*1024), 4<<20)
			for sc.Scan() {
				if out.Len() < 4<<20 {
					out.Write(sc.Bytes())
					out.WriteByte('\n')
				}
				if rc.doneMarker != "" && strings.Contains(sc.Text(), rc.doneMarker) {
					marker = true
					return
				}
			}
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			_ = tree.Kill()
		}
		<-done
		// Wait joins os/exec's stdin copier, even after the child exits.
		if input != nil {
			_ = input.Close()
		}
		if marker {
			_ = tree.Kill()
		}
		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()
		var werr error
		select {
		case werr = <-waitCh:
		case <-ctx.Done():
			_ = tree.Kill()
			werr = <-waitCh
		}
		// Reap anything the command left behind in its group or job.
		_ = tree.Kill()
		if marker {
			return out.Bytes(), nil
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return out.Bytes(), fmt.Errorf("%s timed out after %s", filepath.Base(rc.name), refreshTimeout)
		}
		if werr != nil {
			return out.Bytes(), fmt.Errorf("%s: %w", filepath.Base(rc.name), werr)
		}
		return out.Bytes(), nil
	}
}

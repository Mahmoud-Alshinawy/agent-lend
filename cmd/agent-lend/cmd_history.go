package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func cmdHistory(ctx context.Context, a *app, args []string) error {
	fs := a.flags("history", "")
	listOnly := fs.Bool("list", false, "print borrowed session history without opening the menu")
	agentFilter := fs.String("agent", "", "filter by agent (claude, codex, opencode, agy)")
	peerFilter := fs.String("peer", "", "filter by lender name or peer ID")
	deleteID := fs.String("delete", "", "remove one history entry by ID")
	clearAll := fs.Bool("clear", false, "clear all saved borrowed session history")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *clearAll && *deleteID != "" {
		return usagef("pass either --clear or --delete, not both")
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	hb := borrower.NewHistoryBook(paths.DataDir)

	if *clearAll {
		if a.canUseRawPicker() {
			idx, err := a.pick("Clear all borrowed session history?", "Confirm", []string{"Clear all history"}, -1)
			if err != nil || idx != 0 {
				return err
			}
		}
		if err := hb.Clear(); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Cleared borrowed session history.")
		return nil
	}

	if *deleteID != "" {
		ok, err := hb.Delete(*deleteID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("history entry %q not found", sanitizeMenuText(*deleteID))
		}
		fmt.Fprintf(a.out, "Deleted history entry %s.\n", sanitizeMenuText(*deleteID))
		return nil
	}

	entries, err := hb.List()
	if err != nil {
		return err
	}
	entries = filterHistoryEntries(entries, *agentFilter, *peerFilter)
	if len(entries) == 0 {
		fmt.Fprintln(a.out, "No borrowed session history found. Run `agent-lend use` to start a session.")
		return nil
	}

	book := borrower.NewLeaseBook(paths.DataDir)
	activeLeases := activeLeaseSet(book, time.Now())

	if *listOnly {
		now := time.Now()
		for _, e := range entries {
			fmt.Fprintf(a.out, "%s  %s\n", sanitizeMenuText(e.ID), formatHistoryOption(e, activeLeases[e.LeaseID], now))
		}
		return nil
	}

	now := time.Now()
	opts := make([]string, len(entries))
	for i, e := range entries {
		opts[i] = formatHistoryOption(e, activeLeases[e.LeaseID], now)
	}
	idx, err := a.pick("Borrowed sessions:", "Pick a session to continue", opts, 0)
	if err != nil {
		return err
	}
	return a.continueHistorySession(ctx, paths, book, entries[idx])
}

func activeLeaseSet(book *borrower.LeaseBook, now time.Time) map[string]bool {
	out := make(map[string]bool)
	leases, err := book.List()
	if err != nil {
		return out
	}
	for _, l := range leases {
		if !l.Expired(now) {
			out[l.LeaseID] = true
		}
	}
	return out
}

func filterHistoryEntries(entries []borrower.BorrowedSession, agentFilter, peerFilter string) []borrower.BorrowedSession {
	agentFilter = strings.TrimSpace(agentFilter)
	if agentFilter != "" {
		agentFilter = canonicalAgent(agentFilter)
	}
	peerFilter = strings.TrimSpace(peerFilter)
	if agentFilter == "" && peerFilter == "" {
		return entries
	}
	out := make([]borrower.BorrowedSession, 0, len(entries))
	for _, e := range entries {
		if agentFilter != "" && canonicalAgent(e.Agent) != agentFilter {
			continue
		}
		if peerFilter != "" && !strings.EqualFold(e.PeerName, peerFilter) && e.PeerID != peerFilter {
			continue
		}
		out = append(out, e)
	}
	return out
}

func formatHistoryOption(e borrower.BorrowedSession, leaseActive bool, now time.Time) string {
	agent := sanitizeMenuText(e.Agent)
	if agent == "" {
		agent = "claude"
	}
	if e.Provider != "" {
		agent += "/" + sanitizeMenuText(e.Provider)
	}
	if e.Mode == protocol.ModeChat {
		agent += " [chat]"
	}
	peer := sanitizeMenuText(e.PeerName)
	if peer == "" {
		peer = sanitizeMenuText(e.PeerID)
	}
	status := "ended"
	if leaseActive && e.LeaseState != "ended" {
		status = "active"
	}

	parts := []string{fmt.Sprintf("%s @ %s [%s]", agent, peer, status)}
	if cwd := shortHistoryDir(e.WorkingDir); cwd != "" {
		parts = append(parts, sanitizeMenuText(cwd))
	}
	when := e.LastUsedAt
	if when.IsZero() {
		when = e.StartedAt
	}
	if !when.IsZero() {
		parts = append(parts, formatRelativeTime(now.Sub(when), when))
	}
	if e.Model != "" {
		parts = append(parts, sanitizeMenuText(e.Model))
	}
	if usage := formatHistoryUsage(e.Usage); usage != "" {
		parts = append(parts, usage)
	}
	if e.Title != "" {
		parts = append(parts, sanitizeMenuText(e.Title))
	}
	return strings.Join(parts, " · ")
}

func formatHistoryUsage(u borrower.SessionUsage) string {
	switch {
	case u.UsedUSD > 0:
		return fmt.Sprintf("$%.2f", u.UsedUSD)
	case u.Requests > 0:
		if u.Requests == 1 {
			return "1 req"
		}
		return fmt.Sprintf("%d reqs", u.Requests)
	case u.InputTokens+u.OutputTokens > 0:
		return fmt.Sprintf("%d tok", u.InputTokens+u.OutputTokens)
	default:
		return ""
	}
}

func shortHistoryDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		cleanDir := filepath.Clean(dir)
		if cleanDir == cleanHome {
			dir = "~"
		} else if strings.HasPrefix(cleanDir, cleanHome+string(filepath.Separator)) {
			dir = "~" + cleanDir[len(cleanHome):]
		}
	}
	if len([]rune(dir)) <= 30 {
		return dir
	}
	base := filepath.Base(dir)
	parent := filepath.Base(filepath.Dir(dir))
	if parent != "." && parent != string(filepath.Separator) && parent != "" {
		return "…/" + parent + "/" + base
	}
	return "…/" + base
}

func formatRelativeTime(d time.Duration, at time.Time) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	default:
		return at.Local().Format("Jan 02")
	}
}

func (a *app) continueHistorySession(ctx context.Context, paths config.Paths, book *borrower.LeaseBook, entry borrower.BorrowedSession) error {
	peer, err := borrower.FindLenderByID(paths.PeersPath(), entry.PeerID)
	if err != nil {
		return fmt.Errorf("lender %q is no longer paired; run `agent-lend join` or remove this entry with `agent-lend history --delete %s`",
			sanitizeMenuText(firstNonEmpty(entry.PeerName, entry.PeerID)), sanitizeMenuText(entry.ID))
	}

	workDir, err := a.resolveHistoryWorkDir(entry.WorkingDir)
	if err != nil {
		return err
	}

	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	env := sessionEnv{
		paths:     paths,
		bcfg:      bcfg,
		book:      book,
		peer:      peer,
		project:   workDir,
		historyID: entry.ID,
	}

	if entry.Mode == protocol.ModeChat {
		return a.continueHistoryChat(ctx, env, entry)
	}
	return a.continueHistoryProxy(ctx, env, entry)
}

func (a *app) resolveHistoryWorkDir(saved string) (string, error) {
	if saved != "" {
		if info, err := os.Stat(saved); err == nil && info.IsDir() {
			return saved, nil
		}
	}
	cwd, cwdErr := os.Getwd()
	if cwdErr != nil {
		return "", fmt.Errorf("saved directory %q no longer exists and current directory could not be read: %w", sanitizeMenuText(saved), cwdErr)
	}
	if saved == "" {
		return cwd, nil
	}
	if !a.canUseRawPicker() {
		return "", fmt.Errorf("saved working directory %q no longer exists", sanitizeMenuText(saved))
	}
	idx, err := a.pick(
		fmt.Sprintf("Saved directory no longer exists (%s):", sanitizeMenuText(shortHistoryDir(saved))),
		"How to continue",
		[]string{fmt.Sprintf("Use current directory (%s)", shortHistoryDir(cwd))},
		-1,
	)
	if err != nil || idx != 0 {
		return "", err
	}
	return cwd, nil
}

func historyResumeArgs(entry borrower.BorrowedSession) []string {
	agent := canonicalAgent(entry.Agent)
	id := strings.TrimSpace(entry.AgentSessionID)
	switch agent {
	case "claude":
		if id != "" {
			return []string{"--resume", id}
		}
		return continueArgs("claude")
	case "codex":
		if id != "" {
			return []string{"resume", id}
		}
		return continueArgs("codex")
	case "opencode":
		if id != "" {
			return []string{"--session", id}
		}
		return continueArgs("opencode")
	case "agy":
		if id != "" {
			return []string{"--conversation=" + id}
		}
		return continueArgs("agy")
	default:
		return nil
	}
}

func (a *app) continueHistoryProxy(ctx context.Context, env sessionEnv, entry borrower.BorrowedSession) error {
	agent := canonicalAgent(entry.Agent)
	if _, err := borrower.FindAgentCLI(agent); err != nil {
		return a.notInstalled(agent)
	}
	resumeArgs := historyResumeArgs(entry)
	source := borrowSource(entry.Source)
	if source == "" {
		if entry.Provider == openCodeGo {
			source = sourceSubscription
		} else {
			source = defaultBorrowSource(agent)
		}
	}

	r := proxyRun{
		agent:          agent,
		agentSpecified: true,
		agentArgs:      resumeArgs,
		interactive:    true,
		source:         source,
		historyID:      entry.ID,
		historySession: entry.AgentSessionID,
		req: protocol.LeaseRequest{
			Agent:          agent,
			Provider:       canonicalProvider(entry.Provider),
			RequestedModel: entry.Model,
			WorkdirHint:    env.project,
		},
	}

	// Case A: Original lease is still active on the lender -> reconnect without popup.
	if entry.LeaseID != "" {
		if lease, ok, err := env.book.Find(entry.LeaseID); err == nil && ok && !lease.Expired(time.Now()) {
			lease.PeerName = env.peer.Name
			conn, err := borrower.Connect(ctx, env.peer, a.dialOptions(env.bcfg))
			if err != nil {
				return err
			}
			st, err := conn.LeaseStatus(ctx, lease.LeaseID)
			if err == nil && (st.State == protocol.LeaseActive || st.State == protocol.LeasePaused) {
				if bErr := validateProxyBilling(lease, st); bErr != nil {
					_ = conn.Close()
					return bErr
				}
				defer func() { _ = conn.Close() }()
				fmt.Fprintf(a.err, "Continuing %s session on active lease %s (%s).\n", agent, sanitizeMenuText(lease.LeaseID), sanitizeMenuText(env.peer.Name))
				return a.runProxy(ctx, conn, env, lease, st, r)
			}
			_ = conn.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil && !strings.Contains(strings.ToLower(err.Error()), "lease not found") {
				return err
			}
			_ = env.book.Remove(lease.LeaseID)
			_ = borrower.NewHistoryBook(env.paths.DataDir).MarkLeaseEnded(lease.LeaseID, time.Now())
		}
	}

	// Case B: Lease expired/ended -> request a fresh lease on the same lender & source, then resume.
	fmt.Fprintf(a.err, "Previous %s lease on %s has ended; requesting a new lease to continue this session.\n", agent, sanitizeMenuText(env.peer.Name))
	r.wantsFresh = true
	return a.useProxy(ctx, env, r)
}

func (a *app) continueHistoryChat(ctx context.Context, env sessionEnv, entry borrower.BorrowedSession) error {
	agent := canonicalAgent(entry.Agent)
	if entry.ResumeKind == borrower.ResumeLeaseOnly {
		fmt.Fprintf(a.err, "Note: headless --chat for %s does not persist conversation turns across disconnects.\n", agent)
	}
	empty := ""
	model := entry.Model
	mode := "ask"
	project := env.project
	sf := &sessionFlags{
		peer:    &env.peer.Name,
		project: &project,
		mode:    &mode,
		exec:    &empty,
		model:   &model,
	}

	// Case A: Original lease still active -> reconnect directly.
	if entry.LeaseID != "" {
		if lease, ok, err := env.book.Find(entry.LeaseID); err == nil && ok && !lease.Expired(time.Now()) {
			conn, err := borrower.Connect(ctx, env.peer, a.dialOptions(env.bcfg))
			if err != nil {
				return err
			}
			st, err := conn.LeaseStatus(ctx, lease.LeaseID)
			if err == nil && (st.State == protocol.LeaseActive || st.State == protocol.LeasePaused) {
				defer func() { _ = conn.Close() }()
				env.sessionID = entry.AgentSessionID
				fmt.Fprintf(a.err, "Continuing %s chat session on active lease %s (%s).\n", agent, sanitizeMenuText(lease.LeaseID), sanitizeMenuText(env.peer.Name))
				return a.runSession(ctx, conn, env, lease.LeaseID, sf)
			}
			_ = conn.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil && !strings.Contains(strings.ToLower(err.Error()), "lease not found") {
				return err
			}
			_ = env.book.Remove(lease.LeaseID)
			_ = borrower.NewHistoryBook(env.paths.DataDir).MarkLeaseEnded(lease.LeaseID, time.Now())
		}
	}

	// Case B: Original chat lease ended -> remote workspace expired; start a fresh lease in saved WorkingDir.
	fmt.Fprintf(a.err, "Previous remote --chat lease on %s has ended (remote workspace expired); requesting a fresh lease in %s.\n",
		sanitizeMenuText(env.peer.Name), sanitizeMenuText(shortHistoryDir(env.project)))
	conn, err := borrower.Connect(ctx, env.peer, a.dialOptions(env.bcfg))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	req := protocol.LeaseRequest{
		Agent:          agent,
		Provider:       canonicalProvider(entry.Provider),
		Mode:           protocol.ModeChat,
		RequestedModel: entry.Model,
		WorkdirHint:    env.project,
	}
	if err := a.prepareLease(ctx, conn, env.peer.Name, &req, true, true); err != nil {
		return err
	}
	a.waitingForApproval(req, env.peer.Name)
	approval, err := conn.RequestLease(ctx, req)
	if err != nil {
		return err
	}
	if err := env.book.Add(borrower.BorrowedLease{
		LeaseID:   approval.LeaseID,
		PeerID:    env.peer.ID,
		PeerName:  env.peer.Name,
		Agent:     canonicalAgent(approval.Agent),
		Provider:  req.Provider,
		Balance:   protocol.Balance{Version: approval.USDVersion, Limit: approval.Budget},
		GrantedAt: time.Now().UTC(),
		ExpiresAt: approval.ExpiresAt,
	}); err != nil {
		return err
	}
	fmt.Fprintf(a.err, "Lease %s approved%s.\n", sanitizeMenuText(approval.LeaseID), untilText(approval.ExpiresAt))
	a.adoptLeaseModel(sf, approval)
	return a.runSession(ctx, conn, env, approval.LeaseID, sf)
}

var claudeSubcommands = []string{
	"accept-program", "agents", "attach", "auth", "auto-mode", "config",
	"doctor", "gateway", "import", "install", "kill", "logs", "mcp",
	"migrate-installer", "plugin", "plugins", "purge", "respawn", "rm",
	"setup-token", "stop", "ultrareview", "update", "upgrade",
}

var claudeValueFlags = []string{
	"--model", "--agent", "--effort", "--permission-mode", "--output-format",
	"--input-format", "--max-budget-usd", "-n", "--name", "-d", "--debug",
	"--debug-file", "--system-prompt", "--append-system-prompt", "--settings",
	"--setting-sources", "--mcp-config", "--plugin-dir", "--plugin-url",
	"--add-dir", "--allowedTools", "--allowed-tools", "--disallowedTools",
	"--disallowed-tools", "--tools", "--betas", "--file", "--agents",
	"--json-schema", "--fallback-model", "--autocompact", "--environment",
	"--cloud", "--from-pr", "--teleport", "--prompt-suggestions",
	"--system-prompt-snapshot", "--permission-prompts", "--session-id",
	"--resume", "-r",
}

// claudeSessionMode inspects pass-through Claude arguments (before "--") to
// decide whether we can safely inject a fresh --session-id UUID and record the
// session in history without breaking subcommands, --help, --version, or
// explicit user resume/session flags.
func claudeSessionMode(args []string) (recordable bool, inject bool, existingID string, resumeKind string) {
	hasExisting := false
	hasFork := false
	firstPosSeen := false
	skipNext := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if skipNext {
			skipNext = false
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if !firstPosSeen {
				firstPosSeen = true
				if slices.Contains(claudeSubcommands, strings.ToLower(arg)) {
					return false, false, "", ""
				}
			}
			continue
		}
		name, val, hasEq := strings.Cut(arg, "=")
		switch name {
		case "-h", "--help", "-v", "--version", "--no-session-persistence":
			return false, false, "", ""
		case "--session-id":
			hasExisting = true
			if hasEq {
				existingID = strings.TrimSpace(val)
			} else if i+1 < len(args) {
				i++
				existingID = strings.TrimSpace(args[i])
			}
		case "--resume", "-r":
			hasExisting = true
			if hasEq {
				if v := strings.TrimSpace(val); v != "" && !strings.HasPrefix(v, "-") {
					existingID = v
				}
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				existingID = strings.TrimSpace(args[i])
			}
		case "--continue", "-c", "--from-pr", "--teleport":
			hasExisting = true
			if !hasEq && (name == "--from-pr" || name == "--teleport") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		case "--fork-session":
			hasExisting = true
			hasFork = true
		default:
			if strings.HasPrefix(name, "-") && !strings.HasPrefix(name, "--") && len(name) > 2 {
				shorts := name[1:]
				if strings.ContainsAny(shorts, "hv") {
					return false, false, "", ""
				}
				if strings.ContainsAny(shorts, "cr") {
					hasExisting = true
				}
			}
			if !hasEq && slices.Contains(claudeValueFlags, name) {
				skipNext = true
			}
		}
	}

	if hasExisting {
		if hasFork {
			return true, false, "", borrower.ResumeCWDLatest
		}
		if existingID != "" {
			return true, false, existingID, borrower.ResumeSessionID
		}
		return true, false, "", borrower.ResumeCWDLatest
	}
	return true, true, "", borrower.ResumeSessionID
}

// extractFlagArg returns the value of flag (e.g. "--conversation") from args before "--".
func extractFlagArg(args []string, names ...string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		k, v, hasEq := strings.Cut(arg, "=")
		for _, want := range names {
			if k == want {
				if hasEq {
					return strings.TrimSpace(v)
				}
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					return strings.TrimSpace(args[i+1])
				}
			}
		}
	}
	return ""
}

func envLookup(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}

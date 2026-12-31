package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Codex detects the OpenAI Codex CLI.
type Codex struct {
	// Binary is the codex executable name or path.
	Binary string
	// LenderHome is the lender's own CODEX_HOME; empty means $CODEX_HOME or
	// ~/.codex.
	LenderHome string

	run runner
}

// NewCodex returns the Codex adapter with production defaults.
func NewCodex() *Codex {
	return &Codex{Binary: "codex", run: execRun}
}

func (c *Codex) Name() string { return "codex" }

// Limits: Codex reports 5h and weekly windows for ChatGPT-plan logins, the
// only ones that can be lent.
func (c *Codex) Limits() QuotaCapabilities {
	return QuotaCapabilities{FiveHourPct: true, WeeklyPct: true}
}

func (c *Codex) lenderHome() (string, error) {
	if c.LenderHome != "" {
		return c.LenderHome, nil
	}
	if v := os.Getenv("CODEX_HOME"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, ".codex"), nil
}

// Detect checks the codex binary, its version and the file-based login.
func (c *Codex) Detect(ctx context.Context) DetectResult {
	res := DetectResult{Agent: c.Name()}
	bin, err := resolveBinary(c.Binary)
	if err != nil {
		res.Problem = "codex is not installed or not on PATH"
		return res
	}
	res.Binary = bin
	out, err := c.run(ctx, runRequest{Name: bin, Args: []string{"--version"}, Timeout: 15 * time.Second})
	if err != nil {
		res.CheckFailed = true
		res.Problem = fmt.Sprintf("codex --version failed: %v", err)
		return res
	}
	res.Version = parseVersion(out)
	home, err := c.lenderHome()
	if err != nil {
		res.Problem = err.Error()
		return res
	}
	data, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		res.Problem = "Codex is not signed in with file storage; run `codex login` (credentials kept only in the OS keyring can't be lent)"
		return res
	}
	defer clear(data)
	var login struct {
		Tokens struct {
			AccessToken string `json:"access_token"`
		} `json:"tokens"`
	}
	if json.Unmarshal(data, &login) != nil || login.Tokens.AccessToken == "" {
		res.Problem = "Codex is not signed in with a ChatGPT plan, the only login that can be lent; run `codex login`"
		return res
	}
	res.AuthOK = true
	return res
}

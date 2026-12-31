package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const opencodeCmdTimeout = 60 * time.Second

// OpenCode detects the OpenCode CLI (v2).
type OpenCode struct {
	// Binary is the opencode executable name or path.
	Binary string

	run runner
	// lenderEnv is the environment for commands that read the lender's own
	// credentials; nil means os.Environ().
	lenderEnv []string
}

// NewOpenCode returns the OpenCode adapter with production defaults.
func NewOpenCode() *OpenCode {
	return &OpenCode{Binary: "opencode", run: execRun}
}

func (o *OpenCode) Name() string { return "opencode" }

// Limits: OpenCode is billed in dollars by the lender proxy.
func (o *OpenCode) Limits() QuotaCapabilities { return QuotaCapabilities{} }

// opencodeCredential is one entry of `opencode auth export`.
type opencodeCredential struct {
	ID            string `json:"id"`
	IntegrationID string `json:"integrationID"`
	Label         string `json:"label"`
	Active        bool   `json:"active"`
	Value         struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	} `json:"value"`
}

// Detect checks the opencode binary, its version and that at least one
// API-key integration is signed in. OAuth integrations are not lent yet:
// a token refresh by the proxy could invalidate the lender's login.
func (o *OpenCode) Detect(ctx context.Context) DetectResult {
	res := DetectResult{Agent: o.Name()}
	bin, err := resolveBinary(o.Binary)
	if err != nil {
		res.Problem = "opencode is not installed or not on PATH"
		return res
	}
	res.Binary = bin
	out, err := o.run(ctx, runRequest{Name: bin, Args: []string{"--version"}, Env: o.lenderEnv, Timeout: 15 * time.Second})
	if err != nil {
		res.CheckFailed = true
		res.Problem = fmt.Sprintf("opencode --version failed: %v", err)
		return res
	}
	res.Version = parseVersion(out)
	raw, err := o.run(ctx, runRequest{Name: bin, Args: []string{"auth", "export", "--standalone"}, Env: o.lenderEnv, Timeout: opencodeCmdTimeout})
	if err != nil {
		res.CheckFailed = true
		res.Problem = "OpenCode credential check failed. Check `opencode auth list` and update OpenCode"
		return res
	}
	defer clear(raw)
	var creds []opencodeCredential
	if err := json.Unmarshal(raw, &creds); err != nil {
		res.CheckFailed = true
		res.Problem = "OpenCode printed credentials agent-lend can't read; check `opencode auth list`"
		return res
	}
	var oauth []string
	for _, c := range creds {
		if c.Value.Type == "key" {
			if c.Value.Key == "" || c.IntegrationID == "" {
				continue
			}
			if !slices.Contains(res.KeyProviders, c.IntegrationID) {
				res.KeyProviders = append(res.KeyProviders, c.IntegrationID)
			}
		} else {
			oauth = append(oauth, c.IntegrationID)
		}
	}
	switch {
	case len(res.KeyProviders) > 0:
		res.AuthOK = true
	case len(oauth) > 0:
		res.Problem = fmt.Sprintf("OpenCode is signed in only through OAuth (%s); only API-key integrations can be lent for now. Add one with `opencode auth login`", strings.Join(oauth, ", "))
	default:
		res.Problem = "OpenCode has no signed-in integration; add an API key with `opencode auth login`"
	}
	return res
}

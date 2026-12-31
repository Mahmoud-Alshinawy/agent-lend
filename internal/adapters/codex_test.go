package adapters

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexDetect(t *testing.T) {
	const plan = `{"auth_mode":"chatgpt","tokens":{"access_token":"at","account_id":"a"}}`
	for _, tt := range []struct {
		name, auth  string
		versionErr  error
		wantAuth    bool
		wantProblem string
	}{
		{name: "plan login", auth: plan, wantAuth: true},
		{name: "keyring only", wantProblem: "file storage"},
		{name: "empty login", auth: `{}`, wantProblem: "ChatGPT plan"},
		{name: "API key", auth: `{"OPENAI_API_KEY":"sk-1"}`, wantProblem: "ChatGPT plan"},
		{name: "broken binary", auth: plan, versionErr: errors.New("exit status 1"), wantProblem: "--version failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			if tt.auth != "" {
				if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(tt.auth), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c := &Codex{Binary: testBinary(t), LenderHome: home, run: func(context.Context, runRequest) ([]byte, error) {
				return []byte("codex-cli 0.180.0\n"), tt.versionErr
			}}
			res := c.Detect(t.Context())
			if res.AuthOK != tt.wantAuth || res.CheckFailed != (tt.versionErr != nil) || (res.Problem == "") != tt.wantAuth || !strings.Contains(res.Problem, tt.wantProblem) {
				t.Errorf("Detect = %+v", res)
			}
			if tt.versionErr == nil && res.Version != "0.180.0" {
				t.Errorf("Version = %q", res.Version)
			}
		})
	}
	missing := &Codex{Binary: "definitely-not-a-real-codex-binary", run: execRun}
	if res := missing.Detect(t.Context()); res.Binary != "" || res.Problem == "" {
		t.Errorf("Detect(missing) = %+v", res)
	}
}

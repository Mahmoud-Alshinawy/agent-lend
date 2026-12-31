package adapters

import (
	"context"
	"strings"
	"testing"
)

const testOpenCodeExport = `[
 {"id":"c1","integrationID":"openai","label":"work","active":true,"value":{"type":"key","key":"sk-openai"}},
 {"id":"c2","integrationID":"anthropic","label":"home","active":true,"value":{"type":"key","key":"sk-anthropic"}},
 {"id":"c3","integrationID":"openai","label":"oauth","active":false,"value":{"type":"oauth","refresh":"rt"}}
]`

func TestOpenCodeDetect(t *testing.T) {
	tests := []struct {
		name, export string
		wantAuth     bool
		wantProblem  string
	}{
		{"key", testOpenCodeExport, true, ""},
		{"oauth only", `[{"integrationID":"github-copilot","value":{"type":"oauth"}}]`, false, "OAuth"},
		{"nothing", `[]`, false, "no signed-in"},
		{"garbage", `nope`, false, "can't read"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oc := &OpenCode{Binary: testBinary(t), run: func(_ context.Context, req runRequest) ([]byte, error) {
				if req.Args[0] == "--version" {
					return []byte("2.5.0"), nil
				}
				return []byte(tt.export), nil
			}}
			res := oc.Detect(context.Background())
			if res.AuthOK != tt.wantAuth || (res.Problem == "") != tt.wantAuth || !strings.Contains(res.Problem, tt.wantProblem) {
				t.Fatalf("Detect = %+v", res)
			}
			if tt.name == "key" && strings.Join(res.KeyProviders, ",") != "openai,anthropic" {
				t.Errorf("KeyProviders = %q, want the API-key integrations only, deduplicated", res.KeyProviders)
			}
			for _, p := range res.KeyProviders {
				if strings.Contains(p, "sk-") {
					t.Errorf("KeyProviders leaks a credential: %q", p)
				}
			}
		})
	}
}

func TestOpenCodeProbeEnvironment(t *testing.T) {
	oc := NewOpenCode()
	oc.Binary = testBinary(t)
	oc.lenderEnv = []string{"PATH=custom"}
	oc.run = func(_ context.Context, req runRequest) ([]byte, error) {
		if strings.Join(req.Env, ",") != "PATH=custom" {
			t.Errorf("environment for %v = %q", req.Args, req.Env)
		}
		if req.Args[0] == "--version" {
			return []byte("2.5.0"), nil
		}
		return []byte(testOpenCodeExport), nil
	}
	if res := oc.Detect(context.Background()); !res.AuthOK {
		t.Fatalf("Detect = %+v", res)
	}
}

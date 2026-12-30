package borrower

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const liteLabel = "Gemini 3.1 Flash-Lite"

// AgyModel returns the wire ID and native CLI selection. Flash-Lite is a
// built-in auxiliary model but needs a custom label for explicit selection.
func AgyModel(model string) (string, string, error) {
	switch model {
	case "", proxypolicy.GeminiLite, liteLabel:
		return proxypolicy.GeminiLite, liteLabel, nil
	case proxypolicy.GeminiFlash, "gemini-3.6-flash-low", "gemini-3.6-flash-medium", "gemini-3.6-flash-high":
		return proxypolicy.GeminiFlash, model, nil
	case proxypolicy.GeminiPro, "gemini-3.1-pro":
		return proxypolicy.GeminiPro, "gemini-3.1-pro", nil
	case "gemini-3.1-pro-low", "gemini-3.1-pro-high":
		return proxypolicy.GeminiPro, model, nil
	}
	return "", "", errors.New("unsupported Gemini model: choose gemini-3.1-flash-lite, gemini-3.6-flash or gemini-3.1-pro-preview")
}

// Keep positional subcommands (login, logout, remote-control, etc.) and
// competing settings out of the launch. Accept values only as flag operands.
func AgyArgs(model string, args []string) (string, []string, error) {
	var out []string
	for i := 0; i < len(args); i++ {
		k, v, set := strings.Cut(args[i], "=")
		switch k {
		case "--continue", "-c", "--sandbox", "--disable-slash-commands", "--new-project":
			if set {
				return "", nil, errors.New("unexpected agy flag value")
			}
			out = append(out, k)
			continue
		case "--model", "--effort", "--mode", "--conversation", "--resume", "-r", "--add-dir", "--project", "--agent", "--print", "-p", "--prompt", "--prompt-interactive", "-i", "--output-format", "--input-format", "--print-timeout", "--json-schema":
			if !set {
				i++
				if i >= len(args) {
					return "", nil, errors.New("missing agy flag value")
				}
				v = args[i]
			}
			if k == "--model" {
				if model != "" || v == "" {
					return "", nil, errors.New("supply one nonempty agy model")
				}
				model = v
			} else {
				out = append(out, k+"="+v)
			}
		default:
			return "", nil, errors.New("unsupported agy argument: session settings, authentication and remote agents are managed by agent-lend")
		}
	}
	_, native, err := AgyModel(model)
	return native, out, err
}

func CheckAgy(ctx context.Context) error {
	path, err := FindAgentCLI("agy")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil || !agyCompatible(strings.TrimSpace(string(b))) {
		return errors.New("native Gemini borrowing requires a compatible agy 1.x version (1.5.30 or newer)")
	}
	return nil
}

func agyLaunch(path string, p LaunchParams) (LaunchSpec, error) {
	if p.Model == "" && !hasFlag(p.AgentArgs, "--model") {
		p.Model = p.LeaseModel
	}
	native, args, err := AgyArgs(p.Model, p.AgentArgs)
	if err != nil {
		return LaunchSpec{}, err
	}
	settings, _ := json.Marshal(map[string]any{
		"modelProvider": "gemini",
		"customModelsConfig": map[string]any{
			"customModels": map[string]any{
				"agent-lend-lite": map[string]string{"modelName": "gemini-api://" + proxypolicy.GeminiLite, "label": liteLabel},
			},
		},
	})
	spec := LaunchSpec{Path: path, Wire: proxypolicy.WireGemini, Args: append([]string{"--settings", string(settings), "--model", native}, args...)}
	for _, kv := range p.BaseEnv {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "GEMINI_API_KEY", "GOOGLE_GEMINI_BASE_URL", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_QUOTA_PROJECT", "GOOGLE_VERTEX_BASE_URL", EnvProxyToken:
			continue
		}
		spec.Env = append(spec.Env, kv)
	}
	spec.Env = append(spec.Env, "GEMINI_API_KEY="+p.Secret, "GOOGLE_GEMINI_BASE_URL="+p.ProxyURL)
	return spec, nil
}

func agyCompatible(v string) bool {
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return false
	}
	var x [3]int
	for i, s := range parts {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return false
		}
		x[i] = n
	}
	return x[0] == 1 && (x[1] > 5 || x[1] == 5 && x[2] >= 30)
}

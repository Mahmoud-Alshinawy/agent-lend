package borrower

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// shimTarget matches the last line of the .cmd file npm writes for a command:
// the program it starts, and whether Node.js runs it.
var shimTarget = regexp.MustCompile(`(?m)("%_prog%"\s+)?"%(?:~dp0|dp0%)\\?([^"%]+)"\s+%\*\s*$`)

// WithoutShim starts the program behind an npm .cmd file directly. cmd.exe
// would parse the arguments again, so quotes, "&" or "%" in a prompt could end
// it early or run another command. Other launchers are returned unchanged.
func WithoutShim(spec LaunchSpec) (LaunchSpec, error) {
	if ext := strings.ToLower(filepath.Ext(spec.Path)); ext != ".cmd" && ext != ".bat" {
		return spec, nil
	}
	unknown := fmt.Errorf("can't pass a prompt safely through %s. Start the agent without a prompt and type it there", spec.Path)
	script, err := os.ReadFile(spec.Path)
	if err != nil {
		return spec, err
	}
	m := shimTarget.FindStringSubmatch(string(script))
	if m == nil {
		return spec, unknown
	}
	dir := filepath.Dir(spec.Path)
	target := filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(m[2], `\`, "/")))
	if _, err := os.Stat(target); err != nil {
		return spec, unknown
	}
	if m[1] == "" {
		if !strings.EqualFold(filepath.Ext(target), ".exe") {
			return spec, unknown
		}
		spec.Path = target
		return spec, nil
	}
	// npm prefers the Node.js installed beside the shim.
	node := filepath.Join(dir, "node.exe")
	if _, err := os.Stat(node); err != nil {
		if node, err = lookPath("node"); err != nil {
			return spec, unknown
		}
	}
	spec.Path = node
	spec.Args = append([]string{target}, spec.Args...)
	return spec, nil
}

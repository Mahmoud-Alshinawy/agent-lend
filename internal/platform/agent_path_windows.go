package platform

import (
	"strings"

	"golang.org/x/sys/windows"
)

// CreateEnvironmentBlock expands the machine and current user's PATH in
// Windows order. Only the search path is needed, never replace the daemon's
// other settings or a child process's isolated environment.
func profilePath() string {
	var token windows.Token
	if windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &token) != nil {
		return ""
	}
	defer token.Close()
	env, err := token.Environ(false)
	if err != nil {
		return ""
	}
	for _, kv := range env {
		if key, value, ok := strings.Cut(kv, "="); ok && strings.EqualFold(key, "PATH") {
			return value
		}
	}
	return ""
}

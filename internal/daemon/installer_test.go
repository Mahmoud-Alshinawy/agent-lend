package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeRunner records commands and fails the ones listed in fail.
type fakeRunner struct {
	mu    sync.Mutex
	calls []string
	fail  map[string]bool
	files map[string][]byte // contents of files named in argv, read at call time
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, cmd)
	for _, a := range args {
		if strings.HasSuffix(a, ".xml") {
			if data, err := os.ReadFile(a); err == nil {
				if f.files == nil {
					f.files = map[string][]byte{}
				}
				f.files[a] = data
			}
		}
	}
	for prefix := range f.fail {
		if strings.HasPrefix(cmd, prefix) {
			return []byte("simulated failure"), errors.New("exit status 1")
		}
	}
	return nil, nil
}

func (f *fakeRunner) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func newTestInstaller(t *testing.T, goos string, r *fakeRunner) *Installer {
	t.Helper()
	home := t.TempDir()
	exe := filepath.Join(home, "My Apps", "agent-lend")
	if goos == "linux" {
		exe = "/opt/My Apps/agent-lend" // a Windows test path has backslashes
	}
	return &Installer{
		GOOS:    goos,
		Home:    home,
		Exe:     exe,
		UID:     501,
		User:    `HOST\me`,
		TempDir: t.TempDir(),
		Run:     r.run,
	}
}

func TestInstaller_Linux(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{}
	in := newTestInstaller(t, "linux", r)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if err := in.Install(ctx); err != nil {
			t.Fatalf("Install #%d: %v", i+1, err)
		}
	}
	unit, err := os.ReadFile(in.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), `ExecStart="`+in.Exe+`" daemon`) {
		t.Errorf("unit ExecStart wrong:\n%s", unit)
	}
	if !in.Installed(ctx) {
		t.Error("Installed = false after Install")
	}
	want := []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable agent-lend.service",
		"systemctl --user restart agent-lend.service",
	}
	if got := r.commands()[:3]; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("commands = %q, want %q", got, want)
	}

	for i := 0; i < 2; i++ {
		if err := in.Uninstall(ctx); err != nil {
			t.Fatalf("Uninstall #%d: %v", i+1, err)
		}
	}
	if in.Installed(ctx) {
		t.Error("Installed = true after Uninstall")
	}
}

func TestInstaller_RefusesBadPathBeforeChangingAnything(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"linux", "darwin", "windows"} {
		r := &fakeRunner{}
		in := newTestInstaller(t, goos, r)
		in.Exe = "/opt/bad\x01path/agent-lend"
		if err := in.Install(context.Background()); err == nil || !strings.Contains(err.Error(), "move agent-lend") {
			t.Errorf("%s: err = %v", goos, err)
		}
		if got := r.commands(); len(got) != 0 {
			t.Errorf("%s: ran %q", goos, got)
		}
		for _, dir := range []string{in.Home, in.TempDir} {
			if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
				t.Errorf("%s: wrote %v, %v", goos, left, err)
			}
		}
	}
}

func TestInstaller_LinuxHonoursXDGConfigHome(t *testing.T) {
	t.Parallel()
	in := newTestInstaller(t, "linux", &fakeRunner{})
	in.ConfigHome = filepath.Join(in.Home, "xdg")
	if want := filepath.Join(in.Home, "xdg", "systemd", "user", SystemdUnitName); in.Path() != want {
		t.Errorf("Path = %s, want %s", in.Path(), want)
	}
}

func TestInstaller_LinuxReportsSystemctlFailure(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{fail: map[string]bool{"systemctl --user enable": true}}
	in := newTestInstaller(t, "linux", r)
	err := in.Install(context.Background())
	if err == nil || !strings.Contains(err.Error(), "simulated failure") {
		t.Fatalf("Install = %v, want systemctl output in error", err)
	}
}

func TestInstaller_Darwin(t *testing.T) {
	t.Parallel()
	// bootout fails when the agent is not loaded; that must not matter.
	r := &fakeRunner{fail: map[string]bool{"launchctl bootout": true}}
	in := newTestInstaller(t, "darwin", r)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := in.Install(ctx); err != nil {
			t.Fatalf("Install #%d: %v", i+1, err)
		}
	}
	if want := filepath.Join(in.Home, "Library", "LaunchAgents", "dev.agent-lend.daemon.plist"); in.Path() != want {
		t.Errorf("Path = %s", in.Path())
	}
	cmds := r.commands()
	if cmds[1] != "launchctl bootstrap gui/501 "+in.Path() {
		t.Errorf("bootstrap command = %q", cmds[1])
	}
	for i := 0; i < 2; i++ {
		if err := in.Uninstall(ctx); err != nil {
			t.Fatalf("Uninstall #%d: %v", i+1, err)
		}
	}
	if in.Installed(ctx) {
		t.Error("plist still present")
	}
}

func TestInstaller_Windows(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{}
	in := newTestInstaller(t, "windows", r)
	in.Exe = `C:\Program Files\agent-lend\agent-lendd.exe`
	ctx := context.Background()
	if err := in.Install(ctx); err != nil {
		t.Fatal(err)
	}
	var create string
	for _, c := range r.commands() {
		if strings.HasPrefix(c, "schtasks /Create") {
			create = c
		}
	}
	if !strings.HasPrefix(create, "schtasks /Create /TN agent-lend /XML ") || !strings.HasSuffix(create, " /F") {
		t.Fatalf("create command = %q", create)
	}
	xmlPath := strings.Fields(create)[5]
	data := r.files[xmlPath]
	if !strings.Contains(decodeUTF16(t, data), "agent-lendd.exe") {
		t.Error("task XML did not reference agent-lendd.exe")
	}
	if _, err := os.Stat(xmlPath); !errors.Is(err, os.ErrNotExist) {
		t.Error("temporary task XML was not removed")
	}
	for _, c := range r.commands() {
		if strings.Contains(c, "powershell") {
			t.Errorf("installer shelled out to PowerShell: %q", c)
		}
	}
}

func TestInstaller_WindowsUninstallWhenAbsent(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{fail: map[string]bool{"schtasks /Query": true}}
	in := newTestInstaller(t, "windows", r)
	if err := in.Uninstall(context.Background()); err != nil {
		t.Fatalf("Uninstall of missing task = %v", err)
	}
	for _, c := range r.commands() {
		if strings.HasPrefix(c, "schtasks /Delete") {
			t.Error("tried to delete a task that does not exist")
		}
	}
}

func TestInstaller_Unsupported(t *testing.T) {
	t.Parallel()
	in := newTestInstaller(t, "plan9", &fakeRunner{})
	if err := in.Install(context.Background()); err == nil {
		t.Fatal("Install on plan9 succeeded")
	}
}

func TestInstaller_RefusesEphemeralRunnerPaths(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		goos      string
		exe       string
		ephemeral bool
	}{
		{"npx linux", "linux", "/home/me/.npm/_npx/a1b2c3/node_modules/agent-lend-linux-x64/bin/agent-lend", true},
		{"npx windows", "windows", `C:\Users\me\AppData\Local\npm-cache\_npx\abc123\node_modules\agent-lend-win32-x64\bin\agent-lendd.exe`, true},
		{"pnpm dlx", "linux", "/home/me/.cache/pnpm/dlx/deadbeef/node_modules/agent-lend-linux-x64/bin/agent-lend", true},
		{"bunx", "darwin", "/tmp/bunx-501-agent-lend@0.2.0/node_modules/agent-lend-darwin-arm64/bin/agent-lend", true},
		{"yarn dlx", "linux", "/tmp/xfs-1234/dlx-5678/node_modules/agent-lend-linux-x64/bin/agent-lend", true},
		{"npm global linux", "linux", "/usr/local/lib/node_modules/agent-lend/node_modules/agent-lend-linux-x64/bin/agent-lend", false},
		{"npm global windows", "windows", `C:\Users\me\AppData\Roaming\npm\node_modules\agent-lend\node_modules\agent-lend-win32-x64\bin\agent-lendd.exe`, false},
		{"local bin", "linux", "/home/me/.local/bin/agent-lend", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isEphemeralRunnerPath(tc.exe); got != tc.ephemeral {
				t.Fatalf("isEphemeralRunnerPath(%q) = %v, want %v", tc.exe, got, tc.ephemeral)
			}
			if tc.ephemeral {
				r := &fakeRunner{}
				in := newTestInstaller(t, tc.goos, r)
				in.Exe = tc.exe
				err := in.Install(context.Background())
				if err == nil || !strings.Contains(err.Error(), "npm install -g agent-lend") {
					t.Fatalf("Install(%q) = %v, want ephemeral runner error", tc.exe, err)
				}
				if len(r.commands()) != 0 {
					t.Fatalf("Install ran commands on ephemeral path: %v", r.commands())
				}
			}
		})
	}
}

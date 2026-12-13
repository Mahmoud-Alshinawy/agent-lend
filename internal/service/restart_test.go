package service

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

func TestWindowsRestartWaitsForOldDaemonAndRetriesIgnoredRun(t *testing.T) {
	t.Parallel()
	in := newTestInstaller(t, "windows", &fakeRunner{})
	synctest.Test(t, func(t *testing.T) {
		// /End has not completed when the scheduler accepts it. The first
		// /Run was ignored even after the old control channel closed.
		probes, runs := 0, 0
		in.ready = func(context.Context) bool {
			probes++
			return probes <= 2 || runs == 2
		}
		in.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "schtasks" {
				t.Fatalf("unexpected command %q", name)
			}
			switch args[0] {
			case "/Query", "/End":
			case "/Run":
				if probes < 3 {
					t.Fatalf("started before the old daemon stopped")
				}
				runs++
			default:
				t.Fatalf("unexpected scheduler operation %v", args)
			}
			return nil, nil
		}
		if err := in.Restart(t.Context()); err != nil {
			t.Fatal(err)
		}
		if runs != 2 {
			t.Fatalf("runs = %d", runs)
		}
	})
}

func TestWindowsInstallDoesNotReportFalseSuccess(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		ready bool
		want  string
	}{
		{"foreground daemon", true, "still running"},
		{"failed startup", false, "daemon.log"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := &fakeRunner{}
			in := newTestInstaller(t, "windows", r)
			in.daemonLog = filepath.Join(in.Home, "daemon.log")
			in.ready = func(context.Context) bool { return test.ready }
			synctest.Test(t, func(t *testing.T) {
				if err := in.Install(t.Context()); err == nil || !strings.Contains(err.Error(), test.want) {
					t.Fatalf("Install returned %v, want %q", err, test.want)
				}
			})
			if test.ready && strings.Contains(strings.Join(r.commands(), " "), "/Run") {
				t.Fatal("started duplicate task while foreground instance was active")
			}
		})
	}
}

func TestServiceRestartUsesInstalledEntry(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ goos, want string }{
		{"linux", "systemctl --user restart agent-lend.service"},
		{"darwin", "launchctl kickstart -k gui/501/dev.agent-lend.daemon"},
	} {
		t.Run(test.goos, func(t *testing.T) {
			r := &fakeRunner{}
			in := newTestInstaller(t, test.goos, r)
			if err := in.Restart(t.Context()); err == nil {
				t.Fatal("restarted uninstalled service")
			}
			if err := in.Install(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := in.Restart(t.Context()); err != nil {
				t.Fatal(err)
			}
			calls := r.commands()
			if last := calls[len(calls)-1]; last != test.want {
				t.Fatalf("last command %q", last)
			}
		})
	}
}

package platform

import (
	"os"
	"runtime"
	"testing"
)

func TestApprovalResult_Approved(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		outcome ApprovalOutcome
		want    bool
	}{
		{name: "approved once", outcome: ApprovedOnce, want: true},
		{name: "approved always", outcome: ApprovedAlways, want: true},
		{name: "denied", outcome: Denied, want: false},
		{name: "timed out", outcome: TimedOut, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := ApprovalResult{Outcome: tt.outcome}
			if got := r.Approved(); got != tt.want {
				t.Errorf("Approved() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPlatform_CreateEphemeralDir(t *testing.T) {
	t.Parallel()

	p := New()
	dir, err := p.CreateEphemeralDir("test-ephemeral")
	if err != nil {
		t.Fatalf("CreateEphemeralDir() error = %v", err)
	}
	defer dir.Cleanup()

	info, err := os.Stat(dir.Path)
	if err != nil {
		t.Fatalf("Stat(%q) error = %v", dir.Path, err)
	}
	if !info.IsDir() {
		t.Fatalf("%q is not a directory", dir.Path)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Errorf("ephemeral dir perm = %o, want 0700", perm)
		}
	}

	if err := dir.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if _, err := os.Stat(dir.Path); !os.IsNotExist(err) {
		t.Errorf("expected directory %q to be removed after Cleanup()", dir.Path)
	}
}

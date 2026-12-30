package borrower

import "testing"

func TestSessionTitle(t *testing.T) {
	t.Parallel()
	got := sessionTitle("box\x1b]52;c;?\x07", "", "/home/me/proj")
	want := "\x1b]2;[BORROWED: box]52;c;?/claude] /home/me/proj\x07"
	if got != want {
		t.Errorf("sessionTitle default = %q, want %q", got, want)
	}
	gotCodex := sessionTitle("box", "codex", "/home/me/proj")
	wantCodex := "\x1b]2;[BORROWED: box/codex] /home/me/proj\x07"
	if gotCodex != wantCodex {
		t.Errorf("sessionTitle codex = %q, want %q", gotCodex, wantCodex)
	}
}

package client

import "testing"

func TestCleanupPreservesShellCursor(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		alt, bar bool
	}{
		{"native status", false, false},
		{"bar", false, true},
		{"child left alternate screen", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			screen := newVTScreen(80, 24)
			screen.Write([]byte("previous shell output\x1b[24;1Hbottom row"))
			if tt.alt {
				screen.Write([]byte("\x1b[?1049h"))
			}
			screen.Write([]byte("\x1b[1;23r\x1b[12;1H"))
			w := wrapper{out: screen, bar: tt.bar, rows: 24}
			w.filter.alt = tt.alt
			w.cleanup()
			screen.Write([]byte("Borrowed session ended"))
			if screen.alt || screen.bot != 23 || screen.Row(0) != "previous shell output" || screen.Row(11) != "Borrowed session ended" || (screen.Row(23) == "") != tt.bar {
				t.Fatalf("bad handoff: alt=%v bottom=%d rows %q, %q, %q", screen.alt, screen.bot, screen.Row(0), screen.Row(11), screen.Row(23))
			}
		})
	}
}

package client

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func sanitize(in string) string {
	var s Sanitizer
	return string(s.Filter(nil, []byte(in)))
}

func TestSanitizer_Filter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain text", "hello\r\nworld", "hello\r\nworld"},
		{"utf8 text", "héllo ✓ 🚀", "héllo ✓ 🚀"},
		{"sgr colors", "\x1b[1;38;2;255;0;0mred\x1b[0m", "\x1b[1;38;2;255;0;0mred\x1b[0m"},
		{"cursor motion", "\x1b[10;5H\x1b[2K\x1b[3A\x1b[?25l", "\x1b[10;5H\x1b[2K\x1b[3A\x1b[?25l"},
		{"alt screen and bracketed paste", "\x1b[?1049h\x1b[?2004h\x1b[?2026h", "\x1b[?1049h\x1b[?2004h\x1b[?2026h"},
		{"save restore cursor and charset", "\x1b7\x1b8\x1b(B\x1bM", "\x1b7\x1b8\x1b(B\x1bM"},
		{"osc 52 clipboard write bel", "a\x1b]52;c;ZXZpbA==\x07b", "ab"},
		{"osc 52 clipboard read st", "a\x1b]52;c;?\x1b\\b", "ab"},
		{"osc 0 title", "\x1b]0;evil\x07ok", "ok"},
		{"osc 2 title", "\x1b]2;evil\x1b\\ok", "ok"},
		{"osc 8 https link", "\x1b]8;;https://example.com\x07x\x1b]8;;\x07", "\x1b]8;;https://example.com\x1b\\x\x1b]8;;\x1b\\"},
		{"osc 8 file link", "\x1b]8;id=1;file:///tmp/a\x1b\\", "\x1b]8;id=1;file:///tmp/a\x1b\\"},
		{"osc 8 javascript link", "\x1b]8;;javascript:alert(1)\x07x", "x"},
		{"osc 8 custom scheme", "\x1b]8;;ssh://host\x07x", "x"},
		{"dcs decrqss", "a\x1bP$qm\x1b\\b", "ab"},
		{"dcs xtgettcap", "a\x1bP+q544e\x1b\\b", "ab"},
		{"apc pm sos", "\x1b_apc\x1b\\\x1b^pm\x1b\\\x1bXsos\x1b\\ok", "ok"},
		{"dsr", "\x1b[6n\x1b[5n\x1b[?6nok", "ok"},
		{"device attributes", "\x1b[c\x1b[0c\x1b[>c\x1b[=cok", "ok"},
		{"decrqm", "\x1b[?2026$p\x1b[4$pok", "ok"},
		{"xtwinops", "\x1b[8;100;100t\x1b[21t\x1b[22;0tok", "ok"},
		{"q with intermediates or private", "\x1b[2 q\x1b[1\"q\x1b[>qok", "ok"},
		{"decstr kept", "\x1b[!p", "\x1b[!p"},
		{"decid dropped", "a\x1bZb", "ab"},
		{"esc z after intermediate kept", "\x1b#Z", "\x1b#Z"},
		{"raw c1 csi dropped", "a\x9b6nb", "a6nb"},
		{"raw c1 osc dropped", "a\x9d52;c;?\x07b", "a52;c;?\x07b"},
		{"stray continuation", "a\x80\xbfb", "ab"},
		{"overlong and surrogate", "a\xc0\xafb\xed\xa0\x80c", "abc"},
		{"truncated utf8 before esc", "a\xe2\x9c\x1b[1mb", "a\x1b[1mb"},
		{"can aborts osc", "\x1b]52;c;\x18ok", "ok"},
		{"esc restarts sequence", "\x1b[12\x1b[1mok", "\x1b[1mok"},
		{"c0 inside csi executes", "\x1b[1\nm", "\n\x1b[1m"},
		{"unterminated osc held", "ok\x1b]52;c;abc", "ok"},
		{"oversized csi discarded", "\x1b[" + strings.Repeat("1", maxEscapeLen+10) + "mok", "ok"},
		{"oversized osc 8 discarded", "\x1b]8;;https://" + strings.Repeat("a", maxEscapeLen) + "\x07ok", "ok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := sanitize(tt.in); got != tt.want {
				t.Errorf("sanitize(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSanitizer_FilterByteAtATime(t *testing.T) {
	t.Parallel()
	in := "x\x1b]52;c;ZXZpbA==\x07\x1b[31mred\x1bP$qm\x1b\\\x1b]8;;https://a.b\x1b\\é\x1b[6n"
	var s Sanitizer
	var out []byte
	for i := 0; i < len(in); i++ {
		out = s.Filter(out, []byte{in[i]})
	}
	if got, want := string(out), sanitize(in); got != want {
		t.Errorf("byte-at-a-time = %q, whole = %q", got, want)
	}
}

func TestSanitizingWriter_Write(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	w := newSanitizingWriter(&buf)
	for _, chunk := range []string{"a\x1b]5", "2;c;?", "\x07b\x1b[", "1mc"} {
		n, err := w.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	if got := buf.String(); got != "ab\x1b[1mc" {
		t.Errorf("got %q", got)
	}
}

// checkSafe fails if out contains any OSC other than an allowed OSC 8, any
// DCS/APC/PM/SOS introducer, or invalid UTF-8 (which covers raw C1 bytes).
func checkSafe(t *testing.T, out []byte) {
	t.Helper()
	if !utf8.Valid(out) {
		t.Fatalf("output is not valid UTF-8: %q", out)
	}
	for i := 0; i+1 < len(out); i++ {
		if out[i] != esc {
			continue
		}
		switch out[i+1] {
		case 'P', '_', '^', 'X':
			t.Fatalf("string introducer ESC %c survived: %q", out[i+1], out)
		case ']':
			if !bytes.HasPrefix(out[i+2:], []byte("8;")) {
				t.Fatalf("non-hyperlink OSC survived: %q", out)
			}
		}
	}
	if bytes.Contains(out, []byte("\x1b]52")) {
		t.Fatalf("OSC 52 survived: %q", out)
	}
}

func FuzzSanitize(f *testing.F) {
	seeds := []string{
		"\x1b]52;c;ZXZpbA==\x07",
		"\x1b]52;p;?\x1b\\",
		"\x1bP$qm\x1b\\",
		"\x1bP+q544e\x1b\\",
		"\x1b]0;title\x07\x1b[31mtext\x1b[0m",
		"\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\",
		"\x1b\x1b]\x1b]5\x1b]52;\x9d52;\x90q",
		"\x1b[?1049h\x1b[6n\x1b[>c\x1b[21t",
		"é✓\xe2\x9c\x93\xc3",
	}
	for i, s := range seeds {
		f.Add([]byte(s), uint64(i*7919+1))
	}
	f.Fuzz(func(t *testing.T, data []byte, cuts uint64) {
		var whole Sanitizer
		want := whole.Filter(nil, data)
		checkSafe(t, want)

		// Any chunking must produce the same bytes.
		var chunked Sanitizer
		var got []byte
		rest := data
		for len(rest) > 0 {
			n := int(cuts%7) + 1
			cuts = cuts/7 + cuts%13
			if n > len(rest) {
				n = len(rest)
			}
			got = chunked.Filter(got, rest[:n])
			rest = rest[n:]
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("chunked output differs\n got %q\nwant %q", got, want)
		}

		// Sanitized output is a fixed point.
		var again Sanitizer
		if twice := again.Filter(nil, want); !bytes.Equal(twice, want) {
			t.Fatalf("not idempotent\nonce  %q\ntwice %q", want, twice)
		}
	})
}

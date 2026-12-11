package client

import (
	"io"
	"net/url"
	"strings"
	"unicode/utf8"
)

// maxEscapeLen caps how many bytes of a single escape sequence are buffered.
// A longer sequence is still parsed to its end so its tail never leaks as
// text, but it is discarded instead of emitted.
const maxEscapeLen = 4096

type sanitizerState uint8

const (
	stGround    sanitizerState = iota
	stEsc                      // after ESC, collecting intermediates
	stCSI                      // after ESC [
	stOSC                      // after ESC ]
	stOSCEsc                   // ESC seen inside an OSC string
	stString                   // inside DCS, APC, PM or SOS: always dropped
	stStringEsc                // ESC seen inside a dropped string
)

const (
	esc = 0x1b
	bel = 0x07
	can = 0x18
	sub = 0x1a
)

// Sanitizer filters terminal output from the remote PTY before it reaches the
// borrower's terminal. It removes sequences that can read or write the
// clipboard, spoof the window title, query the terminal (whose replies would
// be injected as keyboard input), or carry device control strings, while
// passing colors, cursor motion, alternate screen and other rendering
// sequences through unchanged.
//
// It is a byte-level state machine, so sequences split across Write calls are
// handled exactly as if they had arrived in one piece. It is not safe for
// concurrent use.
type Sanitizer struct {
	state    sanitizerState
	seq      []byte // bytes of the escape sequence being collected
	overflow bool   // seq exceeded maxEscapeLen; drop the sequence when it ends

	utf8Need int    // continuation bytes still expected
	utf8Buf  []byte // pending multi-byte UTF-8 character
}

// Filter appends the safe portion of p to dst and returns the result. Bytes
// belonging to an unfinished sequence are held until a later call completes it.
func (s *Sanitizer) Filter(dst, p []byte) []byte {
	for _, b := range p {
		dst = s.step(dst, b)
	}
	return dst
}

func (s *Sanitizer) step(dst []byte, b byte) []byte {
	switch s.state {
	case stGround:
		return s.ground(dst, b)
	case stEsc:
		return s.escape(dst, b)
	case stCSI:
		return s.csi(dst, b)
	case stOSC:
		return s.osc(dst, b)
	case stOSCEsc:
		if b == '\\' {
			return s.appendOSC(dst)
		}
		// Anything but ST aborts the OSC; the ESC starts a new sequence.
		s.reset()
		s.begin(esc)
		return s.step(dst, b)
	case stString:
		switch b {
		case esc:
			s.state = stStringEsc
		case can, sub:
			s.reset()
		}
		return dst
	case stStringEsc:
		if b == '\\' {
			s.reset()
			return dst
		}
		s.reset()
		s.begin(esc)
		return s.step(dst, b)
	}
	return dst
}

func (s *Sanitizer) ground(dst []byte, b byte) []byte {
	if s.utf8Need > 0 {
		if b >= 0x80 && b <= 0xbf {
			s.utf8Buf = append(s.utf8Buf, b)
			s.utf8Need--
			if s.utf8Need == 0 {
				if validUTF8Prefix(s.utf8Buf) {
					dst = append(dst, s.utf8Buf...)
				}
				s.utf8Buf = s.utf8Buf[:0]
			}
			return dst
		}
		// Truncated character: drop it and handle b on its own.
		s.utf8Need = 0
		s.utf8Buf = s.utf8Buf[:0]
	}

	switch {
	case b == esc:
		s.begin(b)
		return dst
	case b < 0x80:
		return append(dst, b)
	case b >= 0xc2 && b <= 0xdf:
		s.startUTF8(b, 1)
	case b >= 0xe0 && b <= 0xef:
		s.startUTF8(b, 2)
	case b >= 0xf0 && b <= 0xf4:
		s.startUTF8(b, 3)
	}
	// Anything else is a stray continuation byte, a raw C1 control
	// (0x80-0x9f) or a byte that never appears in UTF-8: drop it.
	return dst
}

func (s *Sanitizer) startUTF8(lead byte, need int) {
	s.utf8Buf = append(s.utf8Buf[:0], lead)
	s.utf8Need = need
}

// validUTF8Prefix rejects overlong encodings, surrogates and code points
// above U+10FFFF, which the lead-byte ranges alone do not exclude.
func validUTF8Prefix(c []byte) bool {
	if len(c) < 2 {
		return false
	}
	switch c[0] {
	case 0xe0:
		return c[1] >= 0xa0
	case 0xed:
		return c[1] <= 0x9f
	case 0xf0:
		return c[1] >= 0x90
	case 0xf4:
		return c[1] <= 0x8f
	}
	return true
}

func (s *Sanitizer) begin(b byte) {
	s.state = stEsc
	s.seq = append(s.seq[:0], b)
	s.overflow = false
}

func (s *Sanitizer) reset() {
	s.state = stGround
	s.seq = s.seq[:0]
	s.overflow = false
}

func (s *Sanitizer) collect(b byte) {
	if s.overflow {
		return
	}
	if len(s.seq) >= maxEscapeLen {
		s.overflow = true
		s.seq = s.seq[:0]
		return
	}
	s.seq = append(s.seq, b)
}

// control handles a C0 byte inside a sequence. It reports whether the byte
// was consumed; otherwise the caller keeps parsing.
func (s *Sanitizer) control(dst []byte, b byte) ([]byte, bool) {
	switch b {
	case can, sub:
		s.reset()
		return dst, true
	case esc:
		s.reset()
		s.begin(esc)
		return dst, true
	}
	if b < 0x20 {
		// VT parsers execute C0 controls in the middle of a sequence.
		return append(dst, b), true
	}
	return dst, false
}

func (s *Sanitizer) escape(dst []byte, b byte) []byte {
	if d, ok := s.control(dst, b); ok {
		return d
	}
	if len(s.seq) == 1 {
		switch b {
		case '[':
			s.state = stCSI
			s.collect(b)
			return dst
		case ']':
			s.state = stOSC
			s.collect(b)
			return dst
		case 'P', '_', '^', 'X':
			s.state = stString
			s.seq = s.seq[:0]
			return dst
		case 'Z': // DECID: identification query, answered like DA
			s.reset()
			return dst
		}
	}
	switch {
	case b >= 0x20 && b <= 0x2f:
		s.collect(b)
		return dst
	case b >= 0x30 && b <= 0x7e:
		s.collect(b)
		if !s.overflow {
			dst = append(dst, s.seq...)
		}
		s.reset()
		return dst
	}
	// DEL or a high byte: malformed, drop the sequence.
	s.reset()
	if b >= 0x80 {
		return s.ground(dst, b)
	}
	return dst
}

func (s *Sanitizer) csi(dst []byte, b byte) []byte {
	if d, ok := s.control(dst, b); ok {
		return d
	}
	switch {
	case b >= 0x20 && b <= 0x3f:
		s.collect(b)
		return dst
	case b >= 0x40 && b <= 0x7e:
		s.collect(b)
		if !s.overflow && csiAllowed(s.seq) {
			dst = append(dst, s.seq...)
		}
		s.reset()
		return dst
	}
	s.reset()
	if b >= 0x80 {
		return s.ground(dst, b)
	}
	return dst
}

// csiAllowed decides whether a complete CSI sequence (starting "ESC [") may
// reach the local terminal. It blocks queries whose replies the terminal
// would type back into the session, and window manipulation.
func csiAllowed(seq []byte) bool {
	body := seq[2:]
	final := body[len(body)-1]
	body = body[:len(body)-1]

	var private, intermediates bool
	for _, c := range body {
		switch {
		case c >= 0x20 && c <= 0x2f:
			intermediates = true
		case c >= 0x3c && c <= 0x3f:
			private = true
		}
	}

	switch final {
	case 'n': // DSR, DECXCPR
		return false
	case 'c': // DA1, DA2 (>c), DA3 (=c)
		return false
	case 't': // XTWINOPS: resize, move, report title or geometry
		return false
	case 'p': // DECRQM ($p); DECSTR (!p) and others stay
		return !strings.Contains(string(body), "$")
	case 'q': // DECSCUSR, DECSCA, XTVERSION (>q)
		return !intermediates && !private
	case 'w', 'u': // DECRQPSR ($w), DECRQTSR ($u)
		return !strings.Contains(string(body), "$")
	}
	return true
}

func (s *Sanitizer) osc(dst []byte, b byte) []byte {
	switch b {
	case bel:
		return s.appendOSC(dst)
	case esc:
		s.state = stOSCEsc
		return dst
	case can, sub:
		s.reset()
		return dst
	}
	s.collect(b)
	return dst
}

func (s *Sanitizer) appendOSC(dst []byte) []byte {
	defer s.reset()
	if s.overflow {
		return dst
	}
	payload := string(s.seq[2:]) // strip "ESC ]"
	if !oscHyperlinkAllowed(payload) {
		return dst
	}
	dst = append(dst, esc, ']')
	dst = append(dst, payload...)
	return append(dst, esc, '\\')
}

// oscHyperlinkAllowed permits only OSC 8 hyperlinks ("8;params;uri") whose
// URI is empty (closing a link) or uses http, https or file.
func oscHyperlinkAllowed(payload string) bool {
	rest, ok := strings.CutPrefix(payload, "8;")
	if !ok || !utf8.ValidString(payload) {
		return false
	}
	for i := 0; i < len(payload); i++ {
		if c := payload[i]; c < 0x20 || c == 0x7f {
			return false
		}
	}
	_, uri, ok := strings.Cut(rest, ";")
	if !ok {
		return false
	}
	if uri == "" {
		return true
	}
	u, err := url.Parse(uri)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "file":
		return true
	}
	return false
}

// sanitizingWriter writes the sanitized form of everything written to it.
type sanitizingWriter struct {
	w   io.Writer
	s   Sanitizer
	buf []byte
}

func newSanitizingWriter(w io.Writer) *sanitizingWriter {
	return &sanitizingWriter{w: w}
}

func (sw *sanitizingWriter) Write(p []byte) (int, error) {
	sw.buf = sw.s.Filter(sw.buf[:0], p)
	if len(sw.buf) > 0 {
		if _, err := sw.w.Write(sw.buf); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

package client

// chordFilter implements the ssh-style local escape on the borrower's
// keyboard input: "~." typed at the start of a line (right after Enter, or as
// the first input of the session) disconnects, and "~~" sends a literal "~".
// Every other byte, including Ctrl+C (0x03), passes through unchanged so the
// remote Claude process receives it.
type chordFilter struct {
	lineStart bool
	tilde     bool // a "~" at line start is held, waiting for the next byte
}

func newChordFilter() *chordFilter {
	return &chordFilter{lineStart: true}
}

// Filter appends the bytes of p to forward to dst. It reports disconnect=true
// when the chord completes; bytes after the chord are discarded.
func (f *chordFilter) Filter(dst, p []byte) (out []byte, disconnect bool) {
	for _, b := range p {
		if f.tilde {
			f.tilde = false
			switch b {
			case '.':
				return dst, true
			case '~':
				dst = append(dst, '~')
				f.lineStart = false
				continue
			}
			dst = append(dst, '~')
		} else if f.lineStart && b == '~' {
			f.tilde = true
			continue
		}
		dst = append(dst, b)
		f.lineStart = b == '\r' || b == '\n'
	}
	return dst, false
}

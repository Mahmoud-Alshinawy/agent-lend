package borrower

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// vtFilter passes the child's terminal output through unchanged except for
// what keeps agent-lend's display layers alive:
//
//   - DECSTBM (CSI t;b r) is clamped so the scroll region never covers the
//     bar row, and the region is re-asserted after RIS and alternate-screen
//     switches;
//   - OSC 0/2 window titles are replaced with the borrowed title (the
//     child's own title is kept as a suffix);
//   - full-screen erases and screen switches ask for a bar redraw.
//
// It is a byte-level state machine: sequences split across reads are held
// until complete, so injected output always lands between sequences.
type vtFilter struct {
	// barRow is the 1-based row of the bar (0 = no bar). The child's
	// region ends at barRow-1.
	barRow int

	state vtState
	seq   []byte
	alt   bool
	// Kitty maintains independent keyboard flag stacks on the two screens.
	mainKeys, altKeys int

	// title renders the window title for a child title.
	title func(child string) string
	// redraw is called when the bar was likely erased.
	redraw func()
	// childTitle is the child's last OSC 0/2 title.
	childTitle string
}

type vtState uint8

const (
	vtGround vtState = iota
	vtEsc
	vtCSI
	vtOSC
	vtOSCEsc
	vtStr
	vtStrEsc
)

const maxVTSeq = 8192

func (f *vtFilter) region() []byte {
	if f.barRow <= 1 {
		return nil
	}
	// DECSTBM homes the cursor, so save and restore around it.
	return []byte(fmt.Sprintf("\x1b7\x1b[1;%dr\x1b8", f.barRow-1))
}

// Process appends the filtered form of p to dst.
func (f *vtFilter) Process(dst, p []byte) []byte {
	for _, b := range p {
		switch f.state {
		case vtGround:
			if b == 0x1b {
				f.state = vtEsc
				f.seq = append(f.seq[:0], b)
				continue
			}
			dst = append(dst, b)
		case vtEsc:
			f.seq = append(f.seq, b)
			switch {
			case b == '[':
				f.state = vtCSI
			case b == ']':
				f.state = vtOSC
			case b == 'P' || b == 'X' || b == '^' || b == '_':
				f.state = vtStr
			case b >= 0x20 && b <= 0x2f:
				// intermediate: keep collecting
			case b == 'c' && len(f.seq) == 2:
				// RIS resets the scroll region and clears the screen.
				dst = append(dst, f.seq...)
				dst = append(dst, f.region()...)
				f.alt = false
				f.mainKeys, f.altKeys = 0, 0
				f.done()
				f.notify()
			default:
				dst = append(dst, f.seq...)
				f.done()
			}
		case vtCSI:
			f.seq = append(f.seq, b)
			if b >= 0x40 && b <= 0x7e {
				dst = f.csi(dst)
				f.done()
			} else if len(f.seq) > maxVTSeq {
				dst = append(dst, f.seq...)
				f.done()
			}
		case vtOSC:
			switch b {
			case 0x07:
				dst = f.osc(dst, f.seq[2:], "\x07")
				f.done()
			case 0x1b:
				f.state = vtOSCEsc
			default:
				f.seq = append(f.seq, b)
				if len(f.seq) > maxVTSeq {
					dst = append(dst, f.seq...)
					f.done()
				}
			}
		case vtOSCEsc:
			if b == '\\' {
				dst = f.osc(dst, f.seq[2:], "\x1b\\")
				f.done()
			} else {
				// Not ST: pass what we have and reprocess b as a new escape.
				dst = append(dst, f.seq...)
				f.done()
				dst = f.Process(dst, []byte{0x1b, b})
			}
		case vtStr:
			f.seq = append(f.seq, b)
			if b == 0x1b {
				f.state = vtStrEsc
			} else if len(f.seq) > maxVTSeq {
				dst = append(dst, f.seq...)
				f.seq = f.seq[:0]
			}
		case vtStrEsc:
			f.seq = append(f.seq, b)
			if b == '\\' {
				dst = append(dst, f.seq...)
				f.done()
			} else {
				f.state = vtStr
			}
		}
	}
	return dst
}

func (f *vtFilter) done() {
	f.state = vtGround
	f.seq = f.seq[:0]
}

func (f *vtFilter) notify() {
	if f.redraw != nil {
		f.redraw()
	}
}

// popKeys releases only unbalanced pushes. An unconditional pop at shell
// handoff can reset the caller's own keyboard protocol after a normal exit.
func popKeys(depth int) string {
	if depth == 0 {
		return ""
	}
	return fmt.Sprintf("\x1b[<%du", depth)
}

// csi handles a complete CSI sequence in f.seq.
func (f *vtFilter) csi(dst []byte) []byte {
	body := f.seq[2 : len(f.seq)-1]
	final := f.seq[len(f.seq)-1]
	private := len(body) > 0 && (body[0] == '?' || body[0] == '>' || body[0] == '<' || body[0] == '=')
	switch {
	case final == 'u' && len(body) > 0 && (body[0] == '>' || body[0] == '<'):
		n, err := strconv.Atoi(string(body[1:]))
		if len(body) == 1 || err == nil && n >= 0 {
			depth := &f.mainKeys
			if f.alt {
				depth = &f.altKeys
			}
			if body[0] == '>' {
				*depth++
			} else {
				// Never forward a pop into the caller's keyboard stack.
				if max(1, n) > *depth {
					dst = append(dst, popKeys(*depth)...)
					*depth = 0
					return dst
				}
				*depth -= max(1, n)
			}
		}
	case final == 'r' && !private && f.barRow > 1 && isParams(body):
		top, bottom := 1, f.barRow-1
		ps := splitParams(body)
		if len(ps) > 0 && ps[0] > 0 {
			top = ps[0]
		}
		if len(ps) > 1 && ps[1] > 0 && ps[1] < bottom {
			bottom = ps[1]
		}
		if top >= bottom {
			top = 1
		}
		return append(dst, fmt.Sprintf("\x1b[%d;%dr", top, bottom)...)
	case (final == 'h' || final == 'l') && len(body) > 0 && body[0] == '?':
		for _, p := range splitParams(body[1:]) {
			if p == 1049 || p == 1047 || p == 47 {
				if f.alt && final == 'l' {
					dst = append(dst, popKeys(f.altKeys)...)
					f.altKeys = 0
				}
				f.alt = final == 'h'
				dst = append(dst, f.seq...)
				dst = append(dst, f.region()...)
				f.notify()
				return dst
			}
		}
	case final == 'J' && !private:
		dst = append(dst, f.seq...)
		if ps := splitParams(body); len(ps) > 0 && (ps[0] == 2 || ps[0] == 3) {
			f.notify()
		}
		return dst
	}
	return append(dst, f.seq...)
}

// osc handles an OSC payload; term is the terminator the child used.
func (f *vtFilter) osc(dst, payload []byte, term string) []byte {
	if f.title != nil {
		num, text, ok := bytes.Cut(payload, []byte{';'})
		if ok && (string(num) == "0" || string(num) == "2") {
			f.childTitle = string(text)
			t := f.title(f.childTitle)
			return append(dst, "\x1b]2;"+t+term...)
		}
	}
	dst = append(dst, "\x1b]"...)
	dst = append(dst, payload...)
	return append(dst, term...)
}

func isParams(b []byte) bool {
	for _, c := range b {
		if (c < '0' || c > '9') && c != ';' {
			return false
		}
	}
	return true
}

func splitParams(b []byte) []int {
	if len(b) == 0 {
		return nil
	}
	var out []int
	for _, s := range strings.Split(string(b), ";") {
		s, _, _ = strings.Cut(s, ":")
		n, _ := strconv.Atoi(s)
		out = append(out, n)
	}
	return out
}

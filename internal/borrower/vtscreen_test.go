package borrower

import (
	"strconv"
	"strings"
)

// vtScreen is a tiny terminal emulator for tests: enough of VT100/xterm to
// check where agent-lend's bar ends up (printing, CR/LF with scroll
// regions, CUP, CUU, DECSC/DECRC, DECSTBM, ED, EL, the alternate screen).
type vtScreen struct {
	cols, rows int
	grid       [][]rune
	main       [][]rune
	x, y       int
	sx, sy     int
	top, bot   int
	alt        bool
	title      string
	titleStack []string
	state      int
	seq        []byte
}

func newVTScreen(cols, rows int) *vtScreen {
	s := &vtScreen{cols: cols, rows: rows, top: 0, bot: rows - 1}
	s.grid = s.blank()
	return s
}

func (s *vtScreen) blank() [][]rune {
	g := make([][]rune, s.rows)
	for i := range g {
		g[i] = []rune(strings.Repeat(" ", s.cols))
	}
	return g
}

func (s *vtScreen) Row(i int) string { return strings.TrimRight(string(s.grid[i]), " ") }

func (s *vtScreen) Write(p []byte) (int, error) {
	for _, r := range string(p) {
		s.put(r)
	}
	return len(p), nil
}

func (s *vtScreen) put(r rune) {
	switch s.state {
	case 0:
		switch r {
		case 0x1b:
			s.state, s.seq = 1, s.seq[:0]
		case '\r':
			s.x = 0
		case '\n':
			s.lf()
		case 0x07:
		default:
			if r < 0x20 {
				return
			}
			if s.x >= s.cols {
				s.x = 0
				s.lf()
			}
			s.grid[s.y][s.x] = r
			s.x++
		}
	case 1:
		switch r {
		case '[':
			s.state = 2
		case ']':
			s.state = 3
		case '7':
			s.sx, s.sy = s.x, s.y
			s.state = 0
		case '8':
			s.x, s.y = s.sx, s.sy
			s.state = 0
		case 'c':
			*s = *newVTScreen(s.cols, s.rows)
		default:
			s.state = 0
		}
	case 2:
		s.seq = append(s.seq, string(r)...)
		if r >= 0x40 && r <= 0x7e {
			s.csi(string(s.seq))
			s.state = 0
		}
	case 3:
		if r == 0x07 {
			s.osc(string(s.seq))
			s.state = 0
		} else if r == 0x1b {
			s.state = 4
		} else {
			s.seq = append(s.seq, string(r)...)
		}
	case 4:
		s.osc(string(s.seq))
		s.state = 0
	}
}

func (s *vtScreen) osc(p string) {
	if n, t, ok := strings.Cut(p, ";"); ok && (n == "0" || n == "2") {
		s.title = t
	}
}

func (s *vtScreen) lf() {
	if s.y == s.bot {
		copy(s.grid[s.top:s.bot], s.grid[s.top+1:s.bot+1])
		s.grid[s.bot] = []rune(strings.Repeat(" ", s.cols))
		return
	}
	if s.y < s.rows-1 {
		s.y++
	}
}

func (s *vtScreen) csi(seq string) {
	final := seq[len(seq)-1]
	body := seq[:len(seq)-1]
	private := strings.HasPrefix(body, "?")
	body = strings.TrimPrefix(body, "?")
	var ps []int
	for _, f := range strings.Split(body, ";") {
		n, _ := strconv.Atoi(f)
		ps = append(ps, n)
	}
	arg := func(i, def int) int {
		if i < len(ps) && ps[i] > 0 {
			return ps[i]
		}
		return def
	}
	switch final {
	case 'H':
		s.y, s.x = min(arg(0, 1), s.rows)-1, min(arg(1, 1), s.cols)-1
	case 'A':
		s.y = max(s.y-arg(0, 1), 0)
	case 'r':
		s.top, s.bot = arg(0, 1)-1, arg(1, s.rows)-1
		s.x, s.y = 0, 0
	case 'J':
		if ps[0] == 2 || ps[0] == 3 {
			s.grid = s.blank()
		}
	case 'K':
		if ps[0] == 2 {
			s.grid[s.y] = []rune(strings.Repeat(" ", s.cols))
		}
	case 'h', 'l':
		if private && (ps[0] == 1049 || ps[0] == 47 || ps[0] == 1047) {
			on := final == 'h'
			if on && !s.alt {
				s.main, s.grid, s.alt = s.grid, s.blank(), true
			} else if !on && s.alt {
				s.grid, s.alt = s.main, false
			}
		}
	case 't':
		switch ps[0] {
		case 22:
			s.titleStack = append(s.titleStack, s.title)
		case 23:
			if n := len(s.titleStack); n > 0 {
				s.title, s.titleStack = s.titleStack[n-1], s.titleStack[:n-1]
			}
		}
	}
}

package config

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// ErrAmbiguousPeer means a typed name fits several paired machines.
var ErrAmbiguousPeer = errors.New("matches more than one paired peer")

// invisible reports runes that show nothing (or reorder their neighbours), so
// they could make two different names look the same.
func invisible(r rune) bool {
	switch {
	case unicode.Is(unicode.Cc, r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Variation_Selector, r),
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r), r == '\u2800':
		return true
	}
	return false
}

// maxPeerNameRunes keeps a name on one line of a dialog or listing.
const maxPeerNameRunes = 64

// CleanPeerName drops control and invisible characters from a name another
// machine sent, collapses its spaces and shortens it. Joiners stay, because
// emoji and some scripts need them; peerNameKey ignores those too. NFKC gives
// letters that have several encodings, such as an accented or full-width one,
// the same one.
func CleanPeerName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if invisible(r) && r != '\u200c' && r != '\u200d' && !unicode.Is(unicode.Variation_Selector, r) {
			return -1
		}
		return r
	}, norm.NFKC.String(name))
	// Again, because dropping a character can bring a letter and its accent together.
	name = norm.NFKC.String(strings.Join(strings.Fields(name), " "))
	if peerNameKey(name) == "" {
		return ""
	}
	return shorten(name, maxPeerNameRunes)
}

func shorten(name string, runes int) string {
	if r := []rune(name); len(r) > runes {
		return strings.TrimSpace(string(r[:runes]))
	}
	return name
}

// peerNameKey is equal for names a person would read as the same: it ignores
// case, extra spaces, invisible characters and how accents are encoded. It does
// not know letters of different scripts that look alike.
func peerNameKey(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if invisible(r) {
			return -1
		}
		return r
	}, norm.NFKD.String(name))
	name = strings.Map(func(r rune) rune {
		// The smallest rune of the folding orbit, as strings.EqualFold pairs them.
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			low = min(low, f)
		}
		return low
	}, norm.NFKD.String(name))
	return strings.Join(strings.Fields(name), " ")
}

// SamePeerName reports whether two names read as the same.
func SamePeerName(a, b string) bool { return peerNameKey(a) == peerNameKey(b) }

// SameMachine reports whether p and q are records of one machine: both carry
// the same pinned key. A record without a key matches nothing.
func (p Peer) SameMachine(q Peer) bool {
	pin := strings.TrimSpace(p.SPKIPin)
	return pin != "" && strings.EqualFold(pin, strings.TrimSpace(q.SPKIPin))
}

// DistinctName returns want, or "want (2)", "want (3)" and so on when another
// machine already has that name in either role. own marks the records that
// belong to the machine being named.
func (s *PeerStore) DistinctName(want string, own func(Peer) bool) string {
	taken := make(map[string]bool, len(s.Peers))
	for _, p := range s.Peers {
		if !p.Revoked && !own(p) {
			taken[peerNameKey(p.Name)] = true
		}
	}
	name, base := want, nameWithoutNumber(want)
	for n := 2; taken[peerNameKey(name)]; n++ {
		number := fmt.Sprintf(" (%d)", n)
		name = shorten(base, maxPeerNameRunes-len(number)) + number
	}
	return name
}

func nameWithoutNumber(name string) string {
	i := strings.LastIndex(name, " (")
	if i <= 0 || !strings.HasSuffix(name, ")") {
		return name
	}
	digits := name[i+2 : len(name)-1]
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return name
	}
	return name[:i]
}

// FindPeers returns the peers a typed name or ID means: the one with that ID,
// or else all records of the one machine with that name. Text that fits
// several machines gives an ErrAmbiguousPeer that lists them.
func FindPeers(peers []Peer, nameOrID string) ([]Peer, error) {
	// Cleaned like the saved names, which may have been shortened since a name
	// was written to default_peer.
	key := peerNameKey(CleanPeerName(nameOrID))
	var byID, found []Peer
	for _, p := range peers {
		switch {
		case nameOrID != "" && p.ID == nameOrID:
			byID = append(byID, p)
			found = append(found, p)
		case key != "" && peerNameKey(p.Name) == key:
			found = append(found, p)
		}
	}
	for _, p := range found {
		if p.ID != found[0].ID && !p.SameMachine(found[0]) {
			list := make([]string, len(found))
			for i, c := range found {
				list[i] = fmt.Sprintf("%s (%s, ID %s)", CleanPeerName(c.Name), c.Role, c.ID)
			}
			return nil, fmt.Errorf("ambiguous name: %q %w; use the ID of one of these instead: %s",
				CleanPeerName(nameOrID), ErrAmbiguousPeer, strings.Join(list, ", "))
		}
	}
	if len(byID) > 0 {
		return byID, nil
	}
	return found, nil
}

package main

import (
	"strings"
)

func isKnownAgent(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude", "codex", "opencode", "agy", "antigravity":
		return true
	default:
		return false
	}
}

func canonicalAgent(name string) string {
	a := strings.ToLower(strings.TrimSpace(name))
	if a == "" {
		return "claude"
	}
	if a == "antigravity" {
		return "agy"
	}
	return a
}

// suggestCommand returns the closest command name or alias within Levenshtein
// distance <= 2, or "" if none is close enough.
func suggestCommand(input string) string {
	input = strings.ToLower(strings.TrimSpace(input))
	if input == "" {
		return ""
	}
	best := ""
	bestDist := 3
	for _, c := range commands() {
		if c.hidden {
			continue
		}
		candidates := append([]string{c.name}, c.aliases...)
		for _, cand := range candidates {
			d := levenshtein(input, cand)
			if d < bestDist {
				bestDist = d
				best = cand
			}
		}
	}
	return best
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

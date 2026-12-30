package main

import (
	"regexp"
	"strings"
	"testing"
)

// Commands and flags are typed by people and scripts and started by services,
// agents and T3 Code. Names here are literals on purpose.

func TestCommandContract_Table(t *testing.T) {
	t.Parallel()
	want := []string{
		"init [Setup]", "config [Setup]", "doctor [Setup]", "service [Setup]",
		"lend [Lend]", "invite|pair [Lend]", "watch [Lend]", "peers [Lend]", "stop [Lend]", "status [Lend]",
		"join [Borrow]", "use|borrow [Borrow]", "history|sessions [Borrow]",
		"daemon hidden", "request hidden", "open hidden", "release hidden", "revoke hidden",
		"version []",
		"_mcp-bridge hidden", "_agy-hook hidden", "_statusline hidden", "api hidden",
	}
	var got []string
	for _, c := range commands() {
		kind := "[" + c.group + "]"
		if c.hidden {
			kind = "hidden"
		}
		got = append(got, strings.Join(append([]string{c.name}, c.aliases...), "|")+" "+kind)
	}
	if g, w := strings.Join(got, "\n"), strings.Join(want, "\n"); g != w {
		t.Errorf("commands changed\n got:\n%s\nwant:\n%s", g, w)
	}
}

func TestCommandContract_Flags(t *testing.T) {
	t.Parallel()
	flagLine := regexp.MustCompile(`(?m)^  -(\S+)`)
	h := newHarness(t)
	for _, tt := range []struct{ command, flags string }{
		{"init", "name"},
		{"doctor", ""},
		{"service", ""},
		{"lend", ""},
		{"invite", ""},
		{"watch", "once"},
		{"peers list", ""},
		{"peers remove", "reason"},
		{"peers trust", "5h agents hours turns usd weekly"},
		{"peers untrust", ""},
		{"stop", "peer reason summary"},
		{"status", "json"},
		{"join", "as lan name pin tailscale"},
		{"use", "5h agent allow allow-rollover bar chat continue exec hours mode model new no-bar peer peer-id private project provider source tokens turns usd weekly"},
		{"history", "agent clear delete list peer"},
		{"daemon", ""},
		{"request", "5h agent allow allow-rollover exec hours mode model peer private project provider tokens turns usd weekly"},
		{"open", "allow exec lease mode model peer project"},
		{"release", "peer summary"},
		{"revoke", "reason"},
		{"version", ""},
		{"api overview", "skip-doctor"},
		{"api peers probe", "peer"},
		{"api invite", ""},
		{"api join", "alias as code host invite pin tailscale"},
		{"api peer trust", "allowed-agents enabled max-5h max-hours max-turns max-usd max-weekly peer"},
		{"api peer remove", "peer reason"},
		{"api peer pair-back", "peer"},
		{"api config set", "json key value"},
		{"api init", "name reserve"},
		{"api service", ""},
		{"api revoke", "lease reason"},
		{"api release", "lease reason"},
		{"api approvals watch", ""},
		{"api approvals decide", "approve id"},
		{"api proxy-serve", "5h agent hours model peer provider resume tokens usd weekly"},
	} {
		// The api reports help as a usage error, so its stdout stays JSON.
		want := exitOK
		if strings.HasPrefix(tt.command, "api ") {
			want = exitUsage
		}
		if code := h.run(t, "", append(strings.Fields(tt.command), "-h")...); code != want {
			t.Errorf("%s -h: exit %d, want %d", tt.command, code, want)
		}
		help := h.stderr.String()
		if !strings.HasPrefix(help, "Usage: agent-lend "+tt.command+" ") {
			t.Errorf("%s -h printed %q", tt.command, help)
		}
		var flags []string
		for _, m := range flagLine.FindAllStringSubmatch(help, -1) {
			flags = append(flags, m[1])
		}
		if got := strings.Join(flags, " "); got != tt.flags {
			t.Errorf("%s flags = %q, want %q", tt.command, got, tt.flags)
		}
	}
}

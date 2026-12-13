package service

import (
	"bytes"
	"encoding/xml"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestSystemdQuote(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, in, want string }{
		{"plain", "/usr/bin/agent-lend", `"/usr/bin/agent-lend"`},
		{"space", "/opt/My Apps/agent-lend", `"/opt/My Apps/agent-lend"`},
		{"quote and backslash", `/a"b\c`, `"/a\"b\\c"`},
		{"specifier and variable", "/x/100%/$HOME", `"/x/100%%/$$HOME"`},
		{"newline dropped", "/a\n[Service]", `"/a[Service]"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := systemdQuote(tt.in); got != tt.want {
				t.Errorf("systemdQuote(%q) = %s, want %s", tt.in, got, tt.want)
			}
		})
	}
}

func TestSystemdUnit(t *testing.T) {
	t.Parallel()
	unit := SystemdUnit("/home/me/My Tools/agent-lend")
	for _, want := range []string{
		"After=graphical-session.target",
		"PartOf=graphical-session.target",
		`ExecStart="/home/me/My Tools/agent-lend" daemon`,
		"WantedBy=graphical-session.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit missing %q:\n%s", want, unit)
		}
	}
	for _, secret := range []string{"token", "secret", "AGENT_LEND_IPC"} {
		if strings.Contains(strings.ToLower(unit), strings.ToLower(secret)) {
			t.Errorf("unit mentions %q", secret)
		}
	}
}

// plistValues decodes a flat plist dict into key -> raw values.
func plistValues(t *testing.T, data []byte) map[string][]string {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	out := map[string][]string{}
	var key, last string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			last = el.Name.Local
			if last == "true" || last == "false" {
				out[key] = append(out[key], last)
			}
		case xml.CharData:
			s := string(el)
			if strings.TrimSpace(s) == "" {
				continue
			}
			if last == "key" {
				key = s
			} else {
				out[key] = append(out[key], s)
			}
		}
	}
	return out
}

func TestLaunchdPlist_EscapesPaths(t *testing.T) {
	t.Parallel()
	exe := "/Users/me/A&B <tools>/agent-lend"
	data, err := LaunchdPlist(exe, "/Users/me/Library/Logs/agent-lend/daemon.log")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("A&B <tools>")) {
		t.Fatalf("path was not escaped:\n%s", data)
	}
	v := plistValues(t, data)
	if got := v["ProgramArguments"]; len(got) != 2 || got[0] != exe || got[1] != "daemon" {
		t.Errorf("ProgramArguments = %q", got)
	}
	if got := v["LimitLoadToSessionType"]; len(got) != 1 || got[0] != "Aqua" {
		t.Errorf("LimitLoadToSessionType = %q", got)
	}
	if got := v["Label"]; len(got) != 1 || got[0] != LaunchdLabel {
		t.Errorf("Label = %q", got)
	}
	if got := v["RunAtLoad"]; len(got) != 1 || got[0] != "true" {
		t.Errorf("RunAtLoad = %q", got)
	}
}

func decodeUTF16(t *testing.T, b []byte) string {
	t.Helper()
	if len(b) < 2 || b[0] != 0xff || b[1] != 0xfe || len(b)%2 != 0 {
		t.Fatalf("not UTF-16LE with BOM")
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 2; i < len(b); i += 2 {
		u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
	}
	return string(utf16.Decode(u))
}

func TestTaskSchedulerXML(t *testing.T) {
	t.Parallel()
	exe := `C:\Users\O'Neil & Co\agent-lendd.exe`
	data, err := TaskSchedulerXML(exe, `HOST\o'neil`)
	if err != nil {
		t.Fatal(err)
	}
	doc := decodeUTF16(t, data)
	if !strings.HasPrefix(doc, `<?xml version="1.0" encoding="UTF-16"?>`) {
		t.Errorf("missing UTF-16 declaration: %.60s", doc)
	}
	body := doc[strings.Index(doc, "<Task"):]
	var got taskXML
	if err := xml.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("task XML does not parse: %v\n%s", err, doc)
	}
	if got.Exec.Command != exe {
		t.Errorf("Command = %q", got.Exec.Command)
	}
	if got.Settings.ExecutionTimeLimit != "PT0S" {
		t.Errorf("ExecutionTimeLimit = %q, want PT0S (no limit)", got.Settings.ExecutionTimeLimit)
	}
	if !got.Triggers.Logon.Enabled || got.Triggers.Logon.UserID != `HOST\o'neil` {
		t.Errorf("logon trigger = %+v", got.Triggers.Logon)
	}
	if got.Principal.RunLevel != "LeastPrivilege" {
		t.Errorf("RunLevel = %q", got.Principal.RunLevel)
	}
	if !strings.Contains(doc, "&amp; Co") {
		t.Error("ampersand in path was not escaped")
	}
}

func TestFirewallRuleCommand(t *testing.T) {
	t.Parallel()
	got := FirewallRuleCommand(`C:\Users\O'Neil\agent-lendd.exe`, 7433)
	if !strings.HasSuffix(got, `-Program 'C:\Users\O''Neil\agent-lendd.exe'`) {
		t.Errorf("command = %s", got)
	}
	if strings.Count(got, "\n") != 0 {
		t.Error("command must be one line")
	}
}

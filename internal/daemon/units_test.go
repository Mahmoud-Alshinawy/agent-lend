package daemon

import (
	"bytes"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestSystemdExecPath(t *testing.T) {
	// Not parallel: a process being started briefly holds this one's open ports,
	// which other tests check are free.
	tests := []struct{ name, in, want string }{
		{"plain", "/usr/bin/agent-lend", `"/usr/bin/agent-lend"`},
		{"space", "/opt/My Apps/agent-lend", `"/opt/My Apps/agent-lend"`},
		{"specifier", "/x/100%/%h", `"/x/100%%/%%h"`},
		{"variable is literal", "/x/$HOME/${HOME}", `"/x/$HOME/${HOME}"`},
		{"other shell characters", "/a;b|c&d#e~(f)", `"/a;b|c&d#e~(f)"`},
		{"not ASCII", "/محمد/é", `"/محمد/é"`},
		{"double quote", `/a"b`, ""},
		{"single quote", "/a'b", ""},
		{"backslash", `/a\b`, ""},
		{"glob", "/a*b", ""},
		{"question mark", "/a?b", ""},
		{"bracket", "/a[b]", ""},
		{"newline", "/a\n[Service]", ""},
		{"invalid UTF-8", "/a\xff", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := systemdExecPath(tt.in)
			if got != tt.want || (err != nil) != (tt.want == "") {
				t.Errorf("systemdExecPath(%q) = %s, %v; want %s", tt.in, got, err, tt.want)
			}
			if err != nil && !strings.Contains(err.Error(), "move agent-lend") {
				t.Errorf("error does not say what to do: %v", err)
			}
			checkWithSystemd(t, tt.in, err == nil)
		})
	}
}

// checkWithSystemd asks systemd itself, where it is installed, whether it takes
// a unit for the program at path below a temporary folder.
func checkWithSystemd(t *testing.T, path string, want bool) {
	t.Helper()
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		return
	}
	dir := t.TempDir()
	// The folder name comes from the test name, which systemd may refuse.
	if plain, err := os.MkdirTemp("", "agent-lend-unit-"); err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(plain) })
		dir = plain
	}
	exe := dir + path
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	unit, err := SystemdUnit(exe)
	if err != nil {
		if want {
			t.Error(err)
		}
		return
	}
	file := filepath.Join(dir, SystemdUnitName)
	if err := os.WriteFile(file, []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command(analyze, "--user", "verify", file).CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		// Other units on this computer may have problems of their own.
		if strings.Contains(line, SystemdUnitName) {
			t.Errorf("systemd: %s", line)
		}
	}
}

func TestSystemdUnit(t *testing.T) {
	t.Parallel()
	unit, err := SystemdUnit("/home/me/My Tools/agent-lend")
	if err != nil {
		t.Fatal(err)
	}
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

func TestAutoStartXML_KeepsUnusualPaths(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"$HOME", `quo"te`, "apo's", `back\slash`, "100%", "a&b<c>", "محمد é", "]]>", " two  spaces "} {
		exe := "/x/" + dir + "/agent-lend"
		plist, err := LaunchdPlist(exe, "/logs/"+dir)
		if err != nil {
			t.Fatal(err)
		}
		v := plistValues(t, plist)
		if got := v["ProgramArguments"]; len(got) != 2 || got[0] != exe {
			t.Errorf("launchd program = %q, want %q", got, exe)
		}
		if got := v["StandardOutPath"]; len(got) != 1 || got[0] != "/logs/"+dir {
			t.Errorf("launchd log = %q", got)
		}
		task, err := TaskSchedulerXML(exe, "me")
		if err != nil {
			t.Fatal(err)
		}
		doc := decodeUTF16(t, task)
		var got taskXML
		if err := xml.Unmarshal([]byte(doc[strings.Index(doc, "<Task"):]), &got); err != nil || got.Exec.Command != exe {
			t.Errorf("task program = %q, %v; want %q", got.Exec.Command, err, exe)
		}
	}
	for _, bad := range []string{"/a\x01b", "/a\nb", "/a\xffb", "/a\uffffb"} {
		if _, err := LaunchdPlist(bad, "/log"); err == nil {
			t.Errorf("launchd accepted %q", bad)
		}
		if _, err := TaskSchedulerXML(bad, "me"); err == nil {
			t.Errorf("Task Scheduler accepted %q", bad)
		}
	}
}

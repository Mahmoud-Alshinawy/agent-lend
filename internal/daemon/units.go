package daemon

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Identifiers of the installed auto-start entries.
const (
	SystemdUnitName = "agent-lend.service"
	LaunchdLabel    = "dev.agent-lend.daemon"
	TaskName        = "agent-lend"
)

// systemdExecPath quotes the program path of an ExecStart line. The path is not
// an ordinary argument: systemd expands % specifiers in it, but not $ variables,
// and rejects the characters below however they are escaped.
func systemdExecPath(path string) (string, error) {
	if !utf8.ValidString(path) || strings.ContainsFunc(path, unicode.IsControl) || strings.ContainsAny(path, `"'\*?[`) {
		return "", fmt.Errorf("systemd cannot start a program from %q: the path must not contain quotes, backslashes, "+
			"control characters or any of * ? [; move agent-lend to another folder and try again", path)
	}
	return `"` + strings.ReplaceAll(path, "%", "%%") + `"`, nil
}

// checkXMLPath refuses a path that XML cannot hold; encoding/xml would replace
// the characters and register a program that does not exist.
func checkXMLPath(path string) error {
	if !utf8.ValidString(path) || strings.ContainsFunc(path, func(r rune) bool {
		return unicode.IsControl(r) || r == 0xfffe || r == 0xffff
	}) {
		return fmt.Errorf("cannot install auto-start for %q: the path contains control or invalid characters; "+
			"move agent-lend to another folder and try again", path)
	}
	return nil
}

// SystemdUnit renders the systemd --user unit. It is tied to the graphical
// session so approval dialogs and notifications can reach the desktop.
func SystemdUnit(exe string) (string, error) {
	path, err := systemdExecPath(exe)
	if err != nil {
		return "", err
	}
	return `[Unit]
Description=agent-lend lender daemon
After=graphical-session.target
PartOf=graphical-session.target

[Service]
Type=simple
ExecStart=` + path + ` daemon
Restart=on-failure
RestartSec=5

[Install]
WantedBy=graphical-session.target
`, nil
}

// LaunchdPlist renders the LaunchAgent plist. Every string goes through
// encoding/xml, so paths cannot inject plist markup.
func LaunchdPlist(exe, logPath string) ([]byte, error) {
	for _, path := range []string{exe, logPath} {
		if err := checkXMLPath(path); err != nil {
			return nil, err
		}
	}
	type kv struct {
		key   string
		value any // string, bool, []string or []kv
	}
	doc := []kv{
		{"Label", LaunchdLabel},
		{"ProgramArguments", []string{exe, "daemon"}},
		{"RunAtLoad", true},
		{"KeepAlive", []kv{{"SuccessfulExit", false}}},
		{"LimitLoadToSessionType", "Aqua"},
		{"ProcessType", "Interactive"},
		{"StandardOutPath", logPath},
		{"StandardErrorPath", logPath},
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	buf.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "\t")

	str := func(name, v string) error {
		return enc.EncodeElement(v, xml.StartElement{Name: xml.Name{Local: name}})
	}
	var dict func([]kv) error
	dict = func(items []kv) error {
		start := xml.StartElement{Name: xml.Name{Local: "dict"}}
		if err := enc.EncodeToken(start); err != nil {
			return err
		}
		for _, it := range items {
			if err := str("key", it.key); err != nil {
				return err
			}
			var err error
			switch v := it.value.(type) {
			case string:
				err = str("string", v)
			case bool:
				name := "false"
				if v {
					name = "true"
				}
				el := xml.StartElement{Name: xml.Name{Local: name}}
				if err = enc.EncodeToken(el); err == nil {
					err = enc.EncodeToken(el.End())
				}
			case []string:
				arr := xml.StartElement{Name: xml.Name{Local: "array"}}
				if err = enc.EncodeToken(arr); err != nil {
					return err
				}
				for _, s := range v {
					if err = str("string", s); err != nil {
						return err
					}
				}
				err = enc.EncodeToken(arr.End())
			case []kv:
				err = dict(v)
			}
			if err != nil {
				return err
			}
		}
		return enc.EncodeToken(start.End())
	}

	plist := xml.StartElement{Name: xml.Name{Local: "plist"}, Attr: []xml.Attr{{Name: xml.Name{Local: "version"}, Value: "1.0"}}}
	if err := enc.EncodeToken(plist); err != nil {
		return nil, err
	}
	if err := dict(doc); err != nil {
		return nil, err
	}
	if err := enc.EncodeToken(plist.End()); err != nil {
		return nil, err
	}
	if err := enc.Flush(); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// Task Scheduler XML (schema 1.2), marshalled by encoding/xml.
type taskXML struct {
	XMLName   xml.Name `xml:"Task"`
	Version   string   `xml:"version,attr"`
	Xmlns     string   `xml:"xmlns,attr"`
	Info      taskInfo `xml:"RegistrationInfo"`
	Triggers  taskTrig `xml:"Triggers"`
	Principal taskPrin `xml:"Principals>Principal"`
	Settings  taskSet  `xml:"Settings"`
	Exec      taskExec `xml:"Actions>Exec"`
}

type taskInfo struct {
	Description string `xml:"Description"`
}

type taskTrig struct {
	Logon struct {
		Enabled bool   `xml:"Enabled"`
		UserID  string `xml:"UserId"`
	} `xml:"LogonTrigger"`
}

type taskPrin struct {
	ID        string `xml:"id,attr"`
	UserID    string `xml:"UserId"`
	LogonType string `xml:"LogonType"`
	RunLevel  string `xml:"RunLevel"`
}

type taskSet struct {
	MultipleInstancesPolicy    string `xml:"MultipleInstancesPolicy"`
	DisallowStartIfOnBatteries bool   `xml:"DisallowStartIfOnBatteries"`
	StopIfGoingOnBatteries     bool   `xml:"StopIfGoingOnBatteries"`
	ExecutionTimeLimit         string `xml:"ExecutionTimeLimit"`
	Enabled                    bool   `xml:"Enabled"`
	Hidden                     bool   `xml:"Hidden"`
	RestartOnFailure           struct {
		Interval string `xml:"Interval"`
		Count    int    `xml:"Count"`
	} `xml:"RestartOnFailure"`
}

type taskExec struct {
	Command string `xml:"Command"`
}

// TaskSchedulerXML renders a per-user logon task that starts agent-lendd
// with no time limit (the XML form of -AtLogOn and -ExecutionTimeLimit 0).
// It is encoded as UTF-16LE with a BOM, which schtasks /XML expects.
func TaskSchedulerXML(daemonExe, user string) ([]byte, error) {
	if err := checkXMLPath(daemonExe); err != nil {
		return nil, err
	}
	t := taskXML{
		Version: "1.2",
		Xmlns:   "http://schemas.microsoft.com/windows/2004/02/mit/task",
		Info:    taskInfo{Description: "agent-lend lender daemon"},
		Principal: taskPrin{
			ID:        "Author",
			UserID:    user,
			LogonType: "InteractiveToken",
			RunLevel:  "LeastPrivilege",
		},
		Settings: taskSet{
			MultipleInstancesPolicy: "IgnoreNew",
			ExecutionTimeLimit:      "PT0S",
			Enabled:                 true,
		},
		Exec: taskExec{Command: daemonExe},
	}
	t.Triggers.Logon.Enabled = true
	t.Triggers.Logon.UserID = user
	t.Settings.RestartOnFailure.Interval = "PT1M"
	t.Settings.RestartOnFailure.Count = 3

	body, err := xml.MarshalIndent(t, "", "  ")
	if err != nil {
		return nil, err
	}
	doc := `<?xml version="1.0" encoding="UTF-16"?>` + "\n" + string(body) + "\n"
	units := utf16.Encode([]rune(doc))
	out := make([]byte, 2, 2+2*len(units))
	out[0], out[1] = 0xff, 0xfe
	for _, u := range units {
		out = append(out, byte(u), byte(u>>8))
	}
	return out, nil
}

// FirewallRuleCommand is the one-line elevated PowerShell command that lets
// borrowers reach the daemon on private networks. Single quotes are doubled
// so the path stays one literal.
func FirewallRuleCommand(daemonExe string, port uint16) string {
	q := "'" + strings.ReplaceAll(daemonExe, "'", "''") + "'"
	return "New-NetFirewallRule -DisplayName 'agent-lend' -Direction Inbound -Action Allow -Profile Private -RemoteAddress LocalSubnet -Protocol TCP -LocalPort " + strconv.Itoa(int(port)) + " -Program " + q
}

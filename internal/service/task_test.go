package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
)

// taskRunner answers schtasks and PowerShell like a machine with or without the task.
type taskRunner struct {
	registered bool
	state      string
	calls      []string
	imported   string // the XML of the last /Create, decoded
}

func (r *taskRunner) Run(name string, args ...string) (string, error) {
	c := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, c)
	switch {
	case name == "schtasks" && args[0] == "/Query":
		if !r.registered {
			return "ERROR: The system cannot find the file specified.", errors.New("exit status 1")
		}
		return "", nil
	case name == "schtasks" && args[0] == "/Create":
		b, err := os.ReadFile(args[4])
		if err != nil || len(b) < 2 || b[0] != 0xff || b[1] != 0xfe {
			return "bad file", errors.New("exit status 1")
		}
		u := make([]uint16, (len(b)-2)/2)
		for i := range u {
			u[i] = uint16(b[2+2*i]) | uint16(b[3+2*i])<<8
		}
		r.imported = string(utf16.Decode(u))
		if !r.registered {
			r.registered, r.state = true, "Ready"
		}
	case name == "schtasks" && args[0] == "/Run":
		r.state = "Running"
	case name == "schtasks" && args[0] == "/End":
		r.state = "Ready"
	case name == "schtasks" && args[0] == "/Delete":
		r.registered, r.state = false, ""
	case name == "powershell.exe":
		return r.state, nil
	}
	return "", nil
}

func (r *taskRunner) did(prefix string) bool {
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// taskSpec has a program and log path with spaces and XML metacharacters, absolute on this
// system.
func taskSpec(t *testing.T) Spec {
	root := "/Users/ada"
	exe := "reya-browser"
	if runtime.GOOS == "windows" {
		root = `C:\Users\ada`
		exe = "reya-browser.exe"
	}
	return Spec{Exe: filepath.Join(root, "R&D <tools> 'x'", exe), Logs: filepath.Join(root, "AppData Local", "logs")}
}

func TestTaskXMLIsWellFormed(t *testing.T) {
	s := taskSpec(t)
	out, err := TaskXML(s, "S-1-5-21-1-2-3-1001")
	if err != nil {
		t.Fatal(err)
	}
	var task struct {
		Triggers struct {
			Logon struct {
				UserID string `xml:"UserId"`
			} `xml:"LogonTrigger"`
		}
		Principals struct {
			Principal struct {
				UserID    string `xml:"UserId"`
				LogonType string
				RunLevel  string
			}
		}
		Settings struct {
			ExecutionTimeLimit string
		}
		Actions struct {
			Exec struct {
				Command   string
				Arguments string
			}
		}
	}
	// encoding/xml reads only UTF-8; the declaration names the encoding schtasks gets.
	dec := xml.NewDecoder(strings.NewReader(strings.Replace(out, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)))
	if err := dec.Decode(&task); err != nil {
		t.Fatalf("not well-formed: %v\n%s", err, out)
	}
	p := task.Principals.Principal
	if task.Triggers.Logon.UserID != "S-1-5-21-1-2-3-1001" || p.UserID != "S-1-5-21-1-2-3-1001" ||
		p.LogonType != "InteractiveToken" || p.RunLevel != "LeastPrivilege" || task.Settings.ExecutionTimeLimit != "PT0S" {
		t.Errorf("principal or trigger: %+v", task)
	}
	if task.Actions.Exec.Command != s.Exe || taskExe(out) != s.Exe {
		t.Errorf("command %q / %q, want %q", task.Actions.Exec.Command, taskExe(out), s.Exe)
	}
	want := `daemon --log-file ` + winQuote(filepath.Join(s.Logs, "daemon.log")) + ` --exit-ok-if-running`
	if task.Actions.Exec.Arguments != want {
		t.Errorf("arguments %q, want %q", task.Actions.Exec.Arguments, want)
	}
}

func TestTaskXMLRefuses(t *testing.T) {
	s := taskSpec(t)
	withEnv := s
	withEnv.Env = []string{"REYA_BROWSER_HOME=/x"}
	if _, err := TaskXML(withEnv, "S-1-5-21-1"); err == nil || !strings.Contains(err.Error(), "setx") {
		t.Errorf("env: %v", err)
	}
	if _, err := TaskXML(s, ""); err == nil {
		t.Error("no user accepted")
	}
	if _, err := TaskXML(s, "S-1\n<evil/>"); err == nil {
		t.Error("control character in the user accepted")
	}
}

func TestWinQuote(t *testing.T) {
	for in, want := range map[string]string{
		"daemon":            "daemon",
		"":                  `""`,
		`C:\a b\daemon.log`: `"C:\a b\daemon.log"`,
		`C:\a b\`:           `"C:\a b\\"`,
		`say "hi"`:          `"say \"hi\""`,
		`a\"b c`:            `"a\\\"b c"`,
	} {
		if got := winQuote(in); got != want {
			t.Errorf("winQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestTaskName(t *testing.T) {
	a, b := TaskName("S-1-5-21-1-2-3-1001"), TaskName("S-1-5-21-1-2-3-1002")
	if len(a) != len("ReyaBrowser-")+16 || !strings.HasPrefix(a, "ReyaBrowser-") || a == b {
		t.Errorf("task names %q %q", a, b)
	}
	if TaskName("s-1-5-21-1-2-3-1001") != a || TaskName("") != "" {
		t.Error("task name not case-insensitive, or empty SID named")
	}
}

func TestTaskLifecycle(t *testing.T) {
	r := &taskRunner{}
	m := Manager{GOOS: "windows", User: "ada", UserID: "S-1-5-21-1-2-3-1001", Dir: t.TempDir(), Run: r}
	s := taskSpec(t)
	var out bytes.Buffer
	if err := m.Install(s, &out); err != nil {
		t.Fatal(err)
	}
	want, _ := TaskXML(s, m.UserID)
	if r.imported != strings.ReplaceAll(want, "\n", "\r\n") || r.state != "Running" {
		t.Fatalf("first install: state %q calls %v", r.state, r.calls)
	}
	st, err := m.Status(s)
	if err != nil || !st.Installed || !st.Current || !st.Loaded || !st.Running || st.Exe != s.Exe || st.Detail != "state Running" {
		t.Errorf("status %+v %v", st, err)
	}
	// Again, unchanged and running: nothing is re-registered or restarted.
	r.calls = nil
	if err := m.Install(s, &out); err != nil {
		t.Fatal(err)
	}
	if r.did("schtasks /Create") || r.did("schtasks /End") || r.did("schtasks /Run") {
		t.Errorf("unchanged install: %v", r.calls)
	}
	// A new binary path: re-registered and restarted.
	s2 := s
	s2.Exe = filepath.Join(filepath.Dir(s.Exe), "new", filepath.Base(s.Exe))
	r.calls = nil
	if err := m.Install(s2, &out); err != nil {
		t.Fatal(err)
	}
	if !r.did("schtasks /Create") || !r.did("schtasks /End") || !r.did("schtasks /Run") || r.state != "Running" {
		t.Errorf("changed install: %v", r.calls)
	}
	// Stopped (`reya-browser stop`): Start runs it again.
	r.state = "Ready"
	if err := m.Start(); err != nil || r.state != "Running" {
		t.Errorf("start: %v %q", err, r.state)
	}
	if err := m.Uninstall(&out); err != nil {
		t.Fatal(err)
	}
	if r.registered || !r.did("schtasks /Delete /TN "+TaskName(m.UserID)+" /F") {
		t.Errorf("uninstall: %v", r.calls)
	}
	if _, err := os.Stat(m.Path()); err == nil {
		t.Error("the task record is still there")
	}
	st, _ = m.Status(s)
	if st.Installed || st.Loaded || st.Running {
		t.Errorf("after uninstall: %+v", st)
	}
	// Nothing installed: not an error.
	if err := m.Uninstall(&out); err != nil {
		t.Errorf("second uninstall: %v", err)
	}
}

// A task deleted behind our back (Task Scheduler UI) is registered again by install even though
// the record says it is current.
func TestTaskReregisteredWhenGone(t *testing.T) {
	r := &taskRunner{}
	m := Manager{GOOS: "windows", User: "ada", UserID: "S-1-5-21-1", Dir: t.TempDir(), Run: r}
	s := taskSpec(t)
	if err := m.Install(s, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	r.registered, r.state, r.calls = false, "", nil
	if err := m.Install(s, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !r.did("schtasks /Create") || r.state != "Running" {
		t.Errorf("calls %v", r.calls)
	}
}

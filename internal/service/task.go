package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

// Windows runs the service as a per-user Scheduled Task that starts at logon, in the user's own
// interactive session (a Windows service would run in session 0, where a headed browser has no
// desktop). schtasks.exe imports the task from the XML TaskXML writes; a copy of that XML is
// kept at Manager.Path so status can tell whether the task is current.

// TaskName is the Scheduled Task's name for a user, from the user's SID: task names are per
// machine, and a SID (unlike a user name) is unique across domains and never lossy. The name is
// "ReyaBrowser-" and the first 16 hex digits of the SHA-256 of the upper-cased SID; "" for an
// empty SID.
func TaskName(sid string) string {
	sid = strings.ToUpper(strings.TrimSpace(sid))
	if sid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sid))
	return "ReyaBrowser-" + hex.EncodeToString(sum[:8])
}

// winQuote quotes one argument the way CommandLineToArgvW and the Go runtime read it back.
func winQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, r := range s {
		switch r {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes+1)) // the ones written, doubled, and one for the quote
			slashes = 0
		default:
			slashes = 0
		}
		b.WriteRune(r)
	}
	b.WriteString(strings.Repeat(`\`, slashes))
	b.WriteByte('"')
	return b.String()
}

// TaskXML returns the Scheduled Task definition: at logon of userID (a SID or DOMAIN\user), run
// the daemon with the user's own interactive token and least privilege, no time limit, restarted
// when it fails. A task cannot carry environment variables, so a Spec with Env is refused: the
// task inherits the user's persistent environment instead.
func TaskXML(s Spec, userID string) (string, error) {
	if err := s.check(); err != nil {
		return "", err
	}
	if len(s.Env) > 0 {
		return "", fmt.Errorf("service: a Scheduled Task cannot carry environment variables (%s); "+
			"set them as user environment variables (setx NAME value), open a new terminal and install again", strings.Join(s.Env, ", "))
	}
	if userID == "" || strings.ContainsFunc(userID, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", errors.New("service: cannot tell which user the task is for")
	}
	if strings.ContainsRune(s.Exe, '"') {
		return "", fmt.Errorf("service: a program path cannot hold a quote: %q", s.Exe)
	}
	x := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace
	var args []string
	// Like the LaunchAgent: the daemon exits 0 when another one already runs, so the task does
	// not count that as a failure to restart.
	for _, a := range append(s.args(), "--exit-ok-if-running") {
		args = append(args, winQuote(a))
	}
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>Reya Browser background service. Written by reya-browser service install; reya-browser service uninstall removes it.</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>` + x(userID) + `</UserId>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>` + x(userID) + `</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>false</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings>
      <StopOnIdleEnd>false</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>5</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>` + x(s.Exe) + `</Command>
      <Arguments>` + x(strings.Join(args, " ")) + `</Arguments>
    </Exec>
  </Actions>
</Task>
`, nil
}

// taskExe reads the program path back from TaskXML's output.
func taskExe(content string) string {
	_, rest, ok := strings.Cut(content, "<Command>")
	v, _, ok2 := strings.Cut(rest, "</Command>")
	if !ok || !ok2 {
		return ""
	}
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&apos;", "'", "&amp;", "&").Replace(v)
}

// writeUTF16 writes content as UTF-16LE with a byte order mark, the encoding schtasks reads a
// task definition in.
func writeUTF16(w io.Writer, content string) error {
	u := utf16.Encode([]rune(strings.ReplaceAll(content, "\n", "\r\n")))
	b := make([]byte, 2+2*len(u))
	b[0], b[1] = 0xff, 0xfe
	for i, c := range u {
		b[2+2*i], b[3+2*i] = byte(c), byte(c>>8)
	}
	_, err := w.Write(b)
	return err
}

func (m Manager) task() string { return TaskName(m.UserID) }

// registered reports whether schtasks knows the task (never, when the user's SID is unknown).
func (m Manager) registered() bool {
	if m.task() == "" {
		return false
	}
	_, err := m.Run.Run("schtasks", "/Query", "/TN", m.task())
	return err == nil
}

// taskState asks for the task's state (Ready, Running, Disabled, ...) through PowerShell,
// whose state names are not translated, unlike schtasks' output.
func (m Manager) taskState() string {
	out, err := m.Run.Run("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"(Get-ScheduledTask -TaskName '"+strings.ReplaceAll(m.task(), "'", "''")+"').State")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// importTask registers the task from content with schtasks /Create /XML, replacing any task of
// that name.
func (m Manager) importTask(content string) error {
	f, err := os.CreateTemp("", "reya-browser-task-*.xml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := writeUTF16(f, content); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = m.run("schtasks", "/Create", "/TN", m.task(), "/XML", f.Name(), "/F")
	return err
}

// installTask registers the task (when its definition changed, or an earlier install did not
// finish) and starts it, restarting a running one that runs an older definition.
func (m Manager) installTask(content string, stale bool, w io.Writer) error {
	was := m.registered()
	// Asked before the import: replacing the definition does not end a running instance.
	running := was && m.taskState() == "Running"
	if stale || !was {
		if err := m.importTask(content); err != nil {
			return err
		}
		fmt.Fprintln(w, "registered the Scheduled Task", m.task())
	}
	switch {
	case running && stale && was:
		if _, err := m.run("schtasks", "/End", "/TN", m.task()); err != nil {
			return err
		}
		if _, err := m.run("schtasks", "/Run", "/TN", m.task()); err != nil {
			return err
		}
		fmt.Fprintln(w, "restarted", m.task(), "with the new definition (its browser sessions were closed)")
	case running:
		fmt.Fprintln(w, m.task(), "is registered and running")
	default:
		if _, err := m.run("schtasks", "/Run", "/TN", m.task()); err != nil {
			return err
		}
		fmt.Fprintln(w, "started", m.task()+": it starts at every logon and restarts if it fails")
	}
	return nil
}

// uninstallTask ends and deletes the task.
func (m Manager) uninstallTask(w io.Writer) error {
	if !m.registered() {
		return nil
	}
	if m.taskState() == "Running" {
		_, _ = m.Run.Run("schtasks", "/End", "/TN", m.task())
	}
	if _, err := m.run("schtasks", "/Delete", "/TN", m.task(), "/F"); err != nil {
		return err
	}
	fmt.Fprintln(w, "ended and deleted the Scheduled Task", m.task(), "(its browser sessions were closed)")
	return nil
}

// taskRecordName is the file the copy of the task's XML is kept in.
const taskRecordName = "reya-browser-task.xml"

func taskRecord(dir string) string { return filepath.Join(dir, taskRecordName) }

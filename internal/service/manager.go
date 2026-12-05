package service

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Runner runs a service manager command and returns its combined output.
type Runner interface {
	Run(name string, args ...string) (string, error)
}

// ExecRunner runs commands for real.
type ExecRunner struct{}

// Run implements Runner. A program that is not installed gives an error wrapping
// exec.ErrNotFound. On Windows, schtasks and powershell are run from the system directory,
// never looked up on PATH.
func (ExecRunner) Run(name string, args ...string) (string, error) {
	path, err := systemProgram(name)
	if err != nil {
		return "", fmt.Errorf("locating %s: %w", name, err)
	}
	out, err := exec.Command(path, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Manager installs the job for one user.
type Manager struct {
	GOOS string
	UID  int
	User string
	// UserID is, on Windows, who the Scheduled Task runs as: the user's SID or DOMAIN\user.
	UserID string
	// Dir holds the plist (~/Library/LaunchAgents), the unit (~/.config/systemd/user), or on
	// Windows the copy of the Scheduled Task's definition.
	Dir string
	// LingerDir is systemd-logind's linger directory; empty means /var/lib/systemd/linger.
	LingerDir string
	Run       Runner
	// Sleep waits between launchd retries; nil means time.Sleep.
	Sleep func(time.Duration)
}

// State is what Status found.
type State struct {
	Path      string `json:"path"`
	Installed bool   `json:"installed"`
	// Current is false when the installed file differs from what install would write now.
	Current bool `json:"current"`
	// Loaded is, for launchd, that the job is loaded; for systemd, that the unit is enabled.
	Loaded  bool   `json:"loaded"`
	Running bool   `json:"running"`
	Detail  string `json:"detail,omitempty"` // the manager's own words: state, pid, last exit
	// Linger is systemd only: whether the user's services run without a login.
	Linger bool `json:"linger"`
	// Exe is the program the installed job runs; ExeMissing that it no longer exists.
	Exe        string `json:"exe,omitempty"`
	ExeMissing bool   `json:"exe_missing,omitempty"`
}

// installedExe reads the program path back from a job file Plist or Unit wrote.
func installedExe(goos, content string) string {
	if goos == "windows" {
		return taskExe(content)
	}
	if goos == "darwin" {
		_, rest, ok := strings.Cut(content, "<key>ProgramArguments</key>")
		if !ok {
			return ""
		}
		_, rest, ok = strings.Cut(rest, "<string>")
		v, _, ok2 := strings.Cut(rest, "</string>")
		if !ok || !ok2 {
			return ""
		}
		return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&apos;", "'", "&amp;", "&").Replace(v)
	}
	for _, line := range strings.Split(content, "\n") {
		if v, ok := strings.CutPrefix(line, `ExecStart="`); ok {
			v, _, _ = strings.Cut(v, `"`)
			return strings.ReplaceAll(v, "%%", "%")
		}
	}
	return ""
}

// Path is where the job's file lives.
func (m Manager) Path() string {
	if m.GOOS == "windows" {
		return taskRecord(m.Dir)
	}
	if m.GOOS == "darwin" {
		return filepath.Join(m.Dir, Label+".plist")
	}
	return filepath.Join(m.Dir, UnitName)
}

// Render returns the job file for this system.
func (m Manager) Render(s Spec) (string, error) {
	switch m.GOOS {
	case "darwin":
		return Plist(s)
	case "linux":
		return Unit(s)
	case "windows":
		return TaskXML(s, m.UserID)
	}
	return "", fmt.Errorf("service: %s has no supported service manager", m.GOOS)
}

func (m Manager) domain() string { return "gui/" + strconv.Itoa(m.UID) }
func (m Manager) target() string { return m.domain() + "/" + Label }

func (m Manager) sleep(d time.Duration) {
	if m.Sleep != nil {
		m.Sleep(d)
		return
	}
	time.Sleep(d)
}

// run runs a command and turns a failure into an error that carries its output.
func (m Manager) run(name string, args ...string) (string, error) {
	out, err := m.Run.Run(name, args...)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return out, fmt.Errorf("%s is not installed", name)
	case err != nil && out != "":
		return out, fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), out)
	case err != nil:
		return out, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return out, nil
}

// systemd checks that systemctl --user reaches the user's service manager.
func (m Manager) systemd() error {
	_, err := m.run("systemctl", "--user", "show-environment")
	if err == nil {
		return nil
	}
	return fmt.Errorf("systemctl --user cannot reach your user service manager (%v). "+
		"Log in as %s directly (not through su or sudo), or enable lingering with "+
		"`loginctl enable-linger %s` and log in again. Systems without systemd (many containers) "+
		"can run `reya-browser start` instead", err, m.User, m.User)
}

// pendingPath marks a job file that was written but not yet taken up by the service manager:
// it outlives a failed reload, so the next install finishes the job instead of trusting the file.
// Service managers ignore it (a dot file without a unit or plist suffix).
func (m Manager) pendingPath() string {
	return filepath.Join(m.Dir, "."+filepath.Base(m.Path())+".pending")
}

// Install writes the job file and starts the job. Run again, it changes nothing that is already
// right: a job whose definition changed (now, or in an install that failed halfway) is reloaded
// and restarted, one that was stopped is started.
func (m Manager) Install(s Spec, w io.Writer) error {
	content, err := m.Render(s)
	if err != nil {
		return err
	}
	if m.GOOS == "linux" {
		if err := m.systemd(); err != nil {
			return err
		}
	}
	old, _ := os.ReadFile(m.Path())
	changed := string(old) != content
	if changed {
		if err := os.MkdirAll(m.Dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(m.pendingPath(), nil, 0o644); err != nil {
			return err
		}
		if _, err := writeIfChanged(m.Path(), content); err != nil {
			return err
		}
		fmt.Fprintln(w, "wrote", m.Path())
	} else {
		fmt.Fprintln(w, m.Path(), "is up to date")
	}
	_, perr := os.Stat(m.pendingPath())
	stale := perr == nil
	switch m.GOOS {
	case "darwin":
		err = m.installLaunchd(stale, w)
	case "windows":
		err = m.installTask(content, stale, w)
	default:
		err = m.installSystemd(stale, w)
	}
	if err == nil {
		_ = os.Remove(m.pendingPath())
	}
	return err
}

// installLaunchd loads the job; stale means launchd may hold an older definition.
func (m Manager) installLaunchd(stale bool, w io.Writer) error {
	_, err := m.Run.Run("launchctl", "print", m.target())
	loaded := err == nil
	if loaded && !stale {
		// Loaded and current: start it if it was stopped (kickstart without -k leaves a running
		// job alone).
		if _, err := m.run("launchctl", "kickstart", m.target()); err != nil {
			return err
		}
		fmt.Fprintln(w, "the LaunchAgent is loaded")
		return nil
	}
	if loaded {
		if _, err := m.run("launchctl", "bootout", m.target()); err != nil {
			return err
		}
		fmt.Fprintln(w, "unloaded the previous LaunchAgent (its browser sessions were closed)")
	}
	// bootout finishes in the background; bootstrap fails until it has.
	for i := 0; ; i++ {
		_, err = m.run("launchctl", "bootstrap", m.domain(), m.Path())
		if err == nil || i == 10 {
			break
		}
		m.sleep(500 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("%v. A LaunchAgent needs your login session at the screen: "+
			"over SSH without a desktop login it cannot load; use `reya-browser start` there", err)
	}
	fmt.Fprintln(w, "loaded the LaunchAgent: it starts now and at every login, and restarts if it fails")
	return nil
}

// installSystemd reloads systemd (always: a reload is cheap and makes systemd read the file as
// it is now), enables the unit and starts it, or restarts it when it runs an older definition.
func (m Manager) installSystemd(stale bool, w io.Writer) error {
	if _, err := m.run("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if _, err := m.run("systemctl", "--user", "enable", UnitName); err != nil {
		return err
	}
	active := m.active()
	switch {
	case active && stale:
		if _, err := m.run("systemctl", "--user", "restart", UnitName); err != nil {
			return err
		}
		fmt.Fprintln(w, "restarted", UnitName, "with the new unit (its browser sessions were closed)")
	case active:
		fmt.Fprintln(w, UnitName, "is enabled and running")
	default:
		if _, err := m.run("systemctl", "--user", "start", UnitName); err != nil {
			return err
		}
		fmt.Fprintln(w, "enabled and started", UnitName+": it starts at every login and restarts if it fails")
	}
	if !m.linger() {
		fmt.Fprintf(w, "note: it stops when your last login session ends. To keep it running without a login: loginctl enable-linger %s\n", m.User)
	}
	return nil
}

func (m Manager) active() bool {
	out, _ := m.Run.Run("systemctl", "--user", "is-active", UnitName)
	return strings.TrimSpace(out) == "active"
}

func (m Manager) linger() bool {
	dir := m.LingerDir
	if dir == "" {
		dir = "/var/lib/systemd/linger"
	}
	_, err := os.Stat(filepath.Join(dir, m.User))
	return err == nil
}

// Uninstall stops the job and removes its file. Nothing installed is not an error.
func (m Manager) Uninstall(w io.Writer) error {
	_, statErr := os.Lstat(m.Path())
	present := statErr == nil
	switch m.GOOS {
	case "darwin":
		if _, err := m.Run.Run("launchctl", "print", m.target()); err == nil {
			if _, err := m.run("launchctl", "bootout", m.target()); err != nil {
				return err
			}
			fmt.Fprintln(w, "unloaded the LaunchAgent (its browser sessions were closed)")
		}
	case "linux":
		if err := m.systemd(); err != nil {
			if present {
				return err
			}
			fmt.Fprintln(w, "not installed")
			return nil
		}
		if present {
			if _, err := m.run("systemctl", "--user", "disable", "--now", UnitName); err != nil {
				return err
			}
			fmt.Fprintln(w, "stopped and disabled", UnitName)
		}
	case "windows":
		if err := m.uninstallTask(w); err != nil {
			return err
		}
	default:
		return fmt.Errorf("service: %s has no supported service manager", m.GOOS)
	}
	if !present {
		fmt.Fprintln(w, "not installed")
		return nil
	}
	if err := os.Remove(m.Path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_ = os.Remove(m.pendingPath())
	fmt.Fprintln(w, "removed", m.Path())
	if m.GOOS == "linux" {
		_, _ = m.run("systemctl", "--user", "daemon-reload")
		_, _ = m.Run.Run("systemctl", "--user", "reset-failed", UnitName)
	}
	return nil
}

// Status reports whether the job is installed, current and running.
func (m Manager) Status(s Spec) (State, error) {
	st := State{Path: m.Path()}
	want, err := m.Render(s)
	if err != nil {
		return st, err
	}
	if b, err := os.ReadFile(st.Path); err == nil {
		st.Installed, st.Current = true, string(b) == want
		if st.Exe = installedExe(m.GOOS, string(b)); st.Exe != "" {
			_, err := os.Stat(st.Exe)
			st.ExeMissing = err != nil
		}
	}
	switch m.GOOS {
	case "darwin":
		out, err := m.Run.Run("launchctl", "print", m.target())
		if err != nil {
			return st, nil
		}
		st.Loaded = true
		var parts []string
		seen := map[string]bool{}
		for _, line := range strings.Split(out, "\n") {
			// The job's own fields come first; nested sections repeat some names.
			k, v, ok := strings.Cut(strings.TrimSpace(line), " = ")
			if !ok || seen[k] {
				continue
			}
			seen[k] = true
			switch k {
			case "state":
				st.Running = v == "running"
				parts = append(parts, "state "+v)
			case "pid", "last exit code", "runs":
				parts = append(parts, k+" "+v)
			}
		}
		st.Detail = strings.Join(parts, ", ")
	case "linux":
		st.Linger = m.linger()
		if err := m.systemd(); err != nil {
			return st, err
		}
		enabled, _ := m.Run.Run("systemctl", "--user", "is-enabled", UnitName)
		active, _ := m.Run.Run("systemctl", "--user", "is-active", UnitName)
		enabled, active = strings.TrimSpace(enabled), strings.TrimSpace(active)
		st.Loaded, st.Running = enabled == "enabled", active == "active"
		st.Detail = "enabled: " + enabled + ", active: " + active
	case "windows":
		if !m.registered() {
			return st, nil
		}
		st.Loaded = true
		state := m.taskState()
		st.Running = state == "Running"
		if state != "" {
			st.Detail = "state " + state
		}
	}
	return st, nil
}

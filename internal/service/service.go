// Package service runs the background service under the user's own service manager: a launchd
// LaunchAgent on macOS, a systemd user unit on Linux, a per-user Scheduled Task at logon on
// Windows. Plist, Unit and TaskXML are pure functions of a Spec; Manager installs, removes and
// inspects the job through a Runner, so tests never call launchctl, systemctl or schtasks.
package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Names of the job.
const (
	// Label is the launchd label, also the plist's file name without .plist.
	Label = "ai.reya.browser"
	// UnitName is the systemd user unit's file name.
	UnitName = "reya-browser.service"
)

// Spec is what the job runs. It never holds a secret: tokens, keys and passwords stay in their
// files and the configuration, which the service reads when it starts.
type Spec struct {
	// Exe is the absolute path of the reya-browser binary.
	Exe string
	// Logs is the log directory: the daemon writes daemon.log there; on macOS launchd also
	// sends the process's own output to service.log there.
	Logs string
	// Env holds environment variables that decide where the service keeps its files (the data
	// home and XDG base directories), as NAME=value, in the order given.
	Env []string
}

// DirEnv are the variables Env may carry: those that move the data, config and cache
// directories. Anything else, and every REYA_BROWSER_* setting in particular, stays out of the
// job; settings belong in config.toml.
var DirEnv = []string{"REYA_BROWSER_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME"}

// SpecEnv returns the DirEnv variables that getenv gives an absolute path, as NAME=value.
func SpecEnv(getenv func(string) string) []string {
	var env []string
	for _, n := range DirEnv {
		if v := getenv(n); v != "" && filepath.IsAbs(v) {
			env = append(env, n+"="+filepath.Clean(v))
		}
	}
	return env
}

func (s Spec) check() error {
	if !filepath.IsAbs(s.Exe) || !filepath.IsAbs(s.Logs) {
		return errors.New("service: the binary and log paths must be absolute")
	}
	all := append([]string{s.Exe, s.Logs}, s.Env...)
	for _, v := range all {
		if strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return fmt.Errorf("service: %q holds a control character", v)
		}
	}
	for _, kv := range s.Env {
		if name, _, ok := strings.Cut(kv, "="); !ok || name == "" {
			return fmt.Errorf("service: %q is not NAME=value", kv)
		}
	}
	return nil
}

// args is the command line after the executable: the service in the foreground, its log in
// the log directory.
func (s Spec) args() []string {
	return []string{"daemon", "--log-file", filepath.Join(s.Logs, "daemon.log")}
}

// Plist returns the launchd property list of the LaunchAgent.
func Plist(s Spec) (string, error) {
	if err := s.check(); err != nil {
		return "", err
	}
	x := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Written by reya-browser service install; reya-browser service uninstall removes it. -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + Label + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	// launchd cannot be told to leave one exit code alone, so the daemon itself exits 0 when
	// another one already runs (one started with `reya-browser start`), instead of being
	// restarted every ThrottleInterval for as long as that one runs.
	for _, a := range append([]string{s.Exe}, append(s.args(), "--exit-ok-if-running")...) {
		b.WriteString("\t\t<string>" + x(a) + "</string>\n")
	}
	b.WriteString("\t</array>\n")
	if len(s.Env) > 0 {
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
		for _, kv := range s.Env {
			k, v, _ := strings.Cut(kv, "=")
			b.WriteString("\t\t<key>" + x(k) + "</key>\n\t\t<string>" + x(v) + "</string>\n")
		}
		b.WriteString("\t</dict>\n")
	}
	out := x(filepath.Join(s.Logs, "service.log"))
	b.WriteString(`	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ExitTimeOut</key>
	<integer>90</integer>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>` + out + `</string>
	<key>StandardErrorPath</key>
	<string>` + out + `</string>
</dict>
</plist>
`)
	return b.String(), nil
}

// Unit returns the systemd user unit.
func Unit(s Spec) (string, error) {
	if err := s.check(); err != nil {
		return "", err
	}
	// systemd takes the program's path literally apart from %-specifiers, and refuses one with a
	// quote or a backslash however it is escaped.
	if strings.ContainsAny(s.Exe, `"\`) {
		return "", fmt.Errorf("service: systemd cannot run a program whose path holds a quote or a backslash: %q", s.Exe)
	}
	// Other words are quoted: C-style escapes, and %% for systemd's specifiers. Arguments get
	// $$ too, or systemd would expand variables in them.
	quote := func(v string, arg bool) string {
		v = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(v)
		if arg {
			v = strings.ReplaceAll(v, "$", "$$")
		}
		return `"` + v + `"`
	}
	words := []string{`"` + strings.ReplaceAll(s.Exe, "%", "%%") + `"`}
	for _, a := range s.args() {
		words = append(words, quote(a, true))
	}
	var b strings.Builder
	b.WriteString(`# Written by reya-browser service install; reya-browser service uninstall removes it.
[Unit]
Description=Reya Browser background service
StartLimitIntervalSec=300
StartLimitBurst=5

[Service]
Type=simple
ExecStart=` + strings.Join(words, " ") + "\n")
	for _, kv := range s.Env {
		b.WriteString("Environment=" + quote(kv, false) + "\n")
	}
	// mixed: SIGTERM goes to the service alone, which closes its browsers itself; whatever is
	// left when it has exited is killed. 2 and 3 (a usage error, another service already
	// running) do not get better by restarting.
	b.WriteString(`Restart=on-failure
RestartSec=5
RestartPreventExitStatus=2 3
KillMode=mixed
TimeoutStopSec=90

[Install]
WantedBy=default.target
`)
	return b.String(), nil
}

// writeIfChanged writes content to path (mode 0644: the file holds no secret, and launchd
// refuses plists others can write) unless it already holds exactly that. It reports whether
// it wrote.
func writeIfChanged(path, content string) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && string(old) == content {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".reya-browser-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), path)
}

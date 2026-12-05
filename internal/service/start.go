package service

import "fmt"

// Start starts the installed job when it is not running, as install does for a stopped job:
// launchctl kickstart (without -k, which leaves a running job alone), systemctl --user start, or
// schtasks /Run (which leaves a running task alone).
// `reya-browser update` uses it to bring the service back on the new binary after stopping it.
func (m Manager) Start() error {
	switch m.GOOS {
	case "darwin":
		_, err := m.run("launchctl", "kickstart", m.target())
		return err
	case "linux":
		if err := m.systemd(); err != nil {
			return err
		}
		_, err := m.run("systemctl", "--user", "start", UnitName)
		return err
	case "windows":
		_, err := m.run("schtasks", "/Run", "/TN", m.task())
		return err
	}
	return fmt.Errorf("service: %s has no supported service manager", m.GOOS)
}

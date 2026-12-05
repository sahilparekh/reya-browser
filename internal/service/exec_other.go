//go:build !windows

package service

// systemProgram returns name unchanged: launchctl and systemctl are found on PATH.
func systemProgram(name string) (string, error) { return name, nil }

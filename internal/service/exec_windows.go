//go:build windows

package service

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// systemProgram turns the bare names of the Windows tools the Scheduled Task code runs into
// absolute paths under the system directory, so a schtasks.exe or powershell.exe earlier on
// PATH (or in the current directory) is never run. Other names are returned unchanged.
func systemProgram(name string) (string, error) {
	var rel string
	switch strings.ToLower(name) {
	case "schtasks", "schtasks.exe":
		rel = "schtasks.exe"
	case "powershell", "powershell.exe":
		rel = `WindowsPowerShell\v1.0\powershell.exe`
	default:
		return name, nil
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(sys, rel), nil
}

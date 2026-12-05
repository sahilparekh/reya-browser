//go:build windows

package session

import "github.com/sahilparekh/reya-browser/internal/proc"

func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := proc.Info(pid)
	return err == nil && !p.Zombie
}

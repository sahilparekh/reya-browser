//go:build windows

package main

import (
	"github.com/sahilparekh/reya-browser/internal/osperm"
	"golang.org/x/sys/windows/registry"
)

// currentUserID is the SID the Scheduled Task runs as, or "" when it cannot be read.
func currentUserID() string {
	sid, err := osperm.CurrentUserSID()
	if err != nil {
		return ""
	}
	return sid
}

// persistentEnv looks name up in the user's stored environment, then the machine's.
func persistentEnv(name string) (string, bool) {
	for _, k := range []struct {
		root registry.Key
		path string
	}{
		{registry.CURRENT_USER, `Environment`},
		{registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`},
	} {
		key, err := registry.OpenKey(k.root, k.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		v, _, err := key.GetStringValue(name)
		key.Close()
		if err == nil {
			if x, err := registry.ExpandString(v); err == nil {
				v = x
			}
			return v, true
		}
	}
	return "", false
}

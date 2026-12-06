//go:build !darwin && !linux && !windows

package stealth

import "runtime"

// osVersion is unknown on other systems.
func osVersion() string { return "" }

// machineArch falls back to this program's build.
func machineArch() string { return runtime.GOARCH }

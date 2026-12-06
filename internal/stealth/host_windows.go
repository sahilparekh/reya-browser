//go:build windows

package stealth

import (
	"runtime"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// osVersion is what Chrome on Windows reports as its platform version: the
// Universal API contract version, not the kernel's "10.0.<build>". Chromium
// derives it the same way (GetWindowsPlatformVersion in
// components/embedder_support/user_agent_utils.cc).
func osVersion() string {
	build := windows.RtlGetVersion().BuildNumber
	if v, ok := preRS5ContractVersion(build); ok {
		return v
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\WindowsRuntime\WellKnownContracts`,
		registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return contractVersionFallback
	}
	defer k.Close()
	n, _, err := k.GetIntegerValue("Windows.Foundation.UniversalApiContract")
	if err != nil {
		return contractVersionFallback
	}
	return contractVersion(uint32(n))
}

// machineArch reports arm64 on an Arm machine even when this program runs
// emulated as amd64, as Chrome does.
func machineArch() string {
	var process, native uint16
	if err := windows.IsWow64Process2(windows.CurrentProcess(), &process, &native); err == nil {
		switch native {
		case imageFileMachineARM64:
			return "arm64"
		case imageFileMachineAMD64:
			return "amd64"
		}
	}
	return runtime.GOARCH
}

const (
	imageFileMachineAMD64 = 0x8664
	imageFileMachineARM64 = 0xAA64
)

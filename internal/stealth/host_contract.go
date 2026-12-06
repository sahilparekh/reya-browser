package stealth

import "fmt"

// Windows platform versions, as Chrome reports them: the Universal API
// contract version. Releases up to Windows 10 1803 (build 17134) predate the
// registry value and map from the build; later ones read it. Kept free of
// build tags so the mapping is tested everywhere.

// contractVersionFallback is Chrome's answer when the registry value cannot
// be read: the highest contract version it knows.
const contractVersionFallback = "19.0.0"

// preRS5Contracts maps the Windows 10 builds before 1809 to their contract
// major version.
var preRS5Contracts = []struct {
	build uint32
	major int
}{
	{10240, 1}, // 1507
	{10586, 2}, // 1511
	{14393, 3}, // 1607
	{15063, 4}, // 1703
	{16299, 5}, // 1709
	{17134, 6}, // 1803
}

// preRS5ContractVersion returns the version for a build up to 1803, and
// false for a later one.
func preRS5ContractVersion(build uint32) (string, bool) {
	if build > preRS5Contracts[len(preRS5Contracts)-1].build {
		return "", false
	}
	major := preRS5Contracts[0].major
	for _, c := range preRS5Contracts {
		if build >= c.build {
			major = c.major
		}
	}
	return fmt.Sprintf("%d.0.0", major), true
}

// contractVersion formats the registry DWORD: the major version in the high
// word, the minor in the low.
func contractVersion(v uint32) string {
	return fmt.Sprintf("%d.%d.0", v>>16, v&0xffff)
}

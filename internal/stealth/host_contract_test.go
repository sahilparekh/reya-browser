package stealth

import "testing"

func TestWindowsContractVersion(t *testing.T) {
	for _, c := range []struct {
		build uint32
		want  string
		ok    bool
	}{
		{10240, "1.0.0", true},
		{10586, "2.0.0", true},
		{14393, "3.0.0", true},
		{15000, "3.0.0", true},
		{15063, "4.0.0", true},
		{16299, "5.0.0", true},
		{17134, "6.0.0", true},
		{17763, "", false},
		{26100, "", false},
	} {
		got, ok := preRS5ContractVersion(c.build)
		if got != c.want || ok != c.ok {
			t.Errorf("build %d: %q %v, want %q %v", c.build, got, ok, c.want, c.ok)
		}
	}
	if got := contractVersion(0x000F0000); got != "15.0.0" {
		t.Errorf("0x000F0000: %q", got)
	}
	if got := contractVersion(0x00130002); got != "19.2.0" {
		t.Errorf("0x00130002: %q", got)
	}
	for _, v := range []string{"1.0.0", "15.0.0", "19.2.0", contractVersionFallback} {
		if got := normalizeVersion3(v); got != v {
			t.Errorf("normalizeVersion3(%q) = %q", v, got)
		}
	}
}

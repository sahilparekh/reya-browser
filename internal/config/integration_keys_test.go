package config

import (
	"strings"
	"testing"
	"time"
)

// TestSessionNetworkBrowserSecretKeys checks the keys that tune sessions, network capture, the
// browser window and secrets: defaults, every source, and refusals.
func TestSessionNetworkBrowserSecretKeys(t *testing.T) {
	d := testDirs(t)
	c := Default(d)
	if c.Sessions.Max != 4 || c.Network.BodyPolicy != "auto" || c.Browser.Headless != "auto" || c.Browser.RaiseWindow ||
		c.Secrets.Source != "vault" || c.Sessions.PrivateReads || c.Sessions.AgentForce || len(c.Uploads.AllowedRoots) != 0 {
		t.Errorf("defaults = %+v %+v %+v %+v", c.Sessions, c.Network, c.Browser, c.Secrets)
	}

	writeConfig(t, d, `[sessions]
evict_after = "5m"
lease_ttl = "30m"
private_reads = true
agent_force = true

[network]
body_policy = "none"
max_entries = 200
body_max_mb = 2
body_memory_mb = 16
redact_headers = ["x-api-token"]
redact_keys = ["pin"]

[browser]
headless = "false"
raise_window = true

[secrets]
source = "vault+host"
`)
	l, err := Load(Options{Dirs: d, Getenv: envMap(map[string]string{"REYA_BROWSER_HEADLESS": " TRUE "})})
	if err != nil {
		t.Fatal(err)
	}
	c = l.Config
	if c.Sessions.EvictAfter.Std() != 5*time.Minute || c.Sessions.LeaseTTL.Std() != 30*time.Minute || !c.Sessions.PrivateReads || !c.Sessions.AgentForce {
		t.Errorf("sessions = %+v", c.Sessions)
	}
	if c.Network.BodyPolicy != "none" || c.Network.MaxEntries != 200 || c.Network.BodyMaxMB != 2 || c.Network.BodyMemoryMB != 16 ||
		len(c.Network.RedactHeaders) != 1 || len(c.Network.RedactKeys) != 1 {
		t.Errorf("network = %+v", c.Network)
	}
	if !c.Browser.HeadlessFor(true) || !c.Browser.RaiseWindow || c.Secrets.Source != "vault+host" {
		t.Errorf("browser = %+v, secrets = %+v (the environment must win over the file)", c.Browser, c.Secrets)
	}

	for _, b := range []struct {
		mode    string
		display bool
		want    bool
	}{{"auto", true, false}, {"auto", false, true}, {"true", true, true}, {"false", false, false}} {
		if got := (Browser{Headless: b.mode}).HeadlessFor(b.display); got != b.want {
			t.Errorf("headless %s with display=%v: %v", b.mode, b.display, got)
		}
	}

	writeConfig(t, d, "")
	for flag, want := range map[string]string{
		"browser.headless":       `"sometimes" is not one of auto, true, false`,
		"secrets.source":         `"keychain" is not one of vault, host, vault+host, off`,
		"network.body_policy":    `"some" is not one of auto, all, none`,
		"network.max_entries":    "must be between 100 and 50000",
		"sessions.lease_ttl":     "longer than the 2h maximum",
		"network.body_memory_mb": "must be between 1 and 8192",
		"network.body_max_mb":    "is more than network.body_memory_mb (64)",
	} {
		value := map[string]string{"browser.headless": "sometimes", "secrets.source": "keychain", "network.body_policy": "some",
			"network.max_entries": "5", "sessions.lease_ttl": "3h", "network.body_memory_mb": "0", "network.body_max_mb": "65"}[flag]
		_, err := Load(Options{Dirs: d, Getenv: envMap(nil), Flags: []Flag{{Key: flag, Value: value}}})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s=%s: %v, want %q", flag, value, err, want)
		}
	}
}

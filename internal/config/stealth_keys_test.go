package config

import (
	"strings"
	"testing"
)

// TestStealthInputProxyKeys checks the identity, input and proxy keys: defaults, every source,
// masking and refusals.
func TestStealthInputProxyKeys(t *testing.T) {
	c := Default(testDirs(t))
	if !c.Stealth.Identity || c.Input.Mode != "fast" || c.Input.Speed != 0 || c.Proxy.Default != "" ||
		c.Proxy.Check != "on" || c.Proxy.CheckURL == "" {
		t.Errorf("defaults = %+v %+v %+v", c.Stealth, c.Input, c.Proxy)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("defaults do not validate: %v", err)
	}

	l, err := rload(t, `[stealth]
identity = false

[input]
mode = "Careful"
speed = 1

[proxy]
default = "http://<secret>PX_USER</secret>:<secret>PX_PASS</secret>@proxy.example:8080"
check = "warn"
check_url = "https://ip.example/"
`, map[string]string{"REYA_BROWSER_INPUT_SPEED": "1.25"})
	if err != nil {
		t.Fatal(err)
	}
	c = l.Config
	if c.Stealth.Identity || c.Input.Mode != "careful" || c.Input.Speed != 1.25 || c.Proxy.Check != "warn" {
		t.Errorf("loaded = %+v %+v %+v", c.Stealth, c.Input, c.Proxy)
	}
	for _, e := range l.Entries() {
		switch e.Key {
		case "proxy.default":
			if strings.Contains(e.Value, "PX_USER") || !strings.Contains(e.Value, "proxy.example:8080") {
				t.Errorf("proxy.default shown as %s", e.Value)
			}
		case "input.speed":
			if e.Value != "1.25" {
				t.Errorf("input.speed shown as %s", e.Value)
			}
		}
	}

	// A whole number in the file is a speed too.
	if l, err := rload(t, "[input]\nspeed = 2\n", nil); err != nil || l.Config.Input.Speed != 2 {
		t.Errorf("speed = 2: %v", err)
	}

	for _, tc := range []struct{ file, key string }{
		{"[input]\nmode = \"slow\"\n", "input.mode"},
		{"[input]\nspeed = 3.5\n", "input.speed"},
		{"[input]\nspeed = 0.2\n", "input.speed"},
		{"[input]\nspeed = \"fast\"\n", "input.speed"},
		{"[proxy]\ndefault = \"http://alice:hunter2@proxy.example:8080\"\n", "proxy.default"},
		{"[proxy]\ndefault = \"ftp://proxy.example\"\n", "proxy.default"},
		{"[proxy]\ndefault = \"http://proxy.example:8080/path\"\n", "proxy.default"},
		{"[proxy]\ndefault_secret = \"PX\"\n", "proxy.default_secret"},
		{"[proxy]\ndefault = \"http://<secret>PX</secret>@proxy.example:8080\"\ndefault_secret = \"PX\"\n", "proxy.default_secret"},
		{"[proxy]\ndefault = \"http://proxy.example:8080\"\ndefault_secret = \"<secret>PX</secret>\"\n", "proxy.default_secret"},
		{"[proxy]\ncheck = \"maybe\"\n", "proxy.check"},
		{"[proxy]\ncheck_url = \"ftp://x.example/\"\n", "proxy.check_url"},
		{"[proxy]\ncheck_url = \"\"\n", "proxy.check_url"},
	} {
		_, err := rload(t, tc.file, nil)
		if err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%q: err = %v, want one about %s", tc.file, err, tc.key)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows the proxy password: %v", err)
		}
	}
	if _, err := rload(t, "[proxy]\ncheck = \"off\"\ncheck_url = \"\"\n", nil); err != nil {
		t.Errorf("no check URL with the check off: %v", err)
	}
	if _, err := rload(t, "", map[string]string{"REYA_BROWSER_INPUT_SPEED": "quick"}); err == nil {
		t.Error("a speed that is not a number was accepted")
	}
}

// secrets.scripted_sites: auto by default; one of auto, refuse, off.
func TestScriptedSitesKey(t *testing.T) {
	c := Default(testDirs(t))
	if c.Secrets.ScriptedSites != "auto" {
		t.Errorf("default = %q", c.Secrets.ScriptedSites)
	}
	l, err := rload(t, "[secrets]\nscripted_sites = \"Refuse\"\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.Secrets.ScriptedSites != "refuse" {
		t.Errorf("loaded = %q", l.Config.Secrets.ScriptedSites)
	}
	if _, err := rload(t, "[secrets]\nscripted_sites = \"sometimes\"\n", nil); err == nil || !strings.Contains(err.Error(), "secrets.scripted_sites") {
		t.Errorf("a bad mode: %v", err)
	}
}

// secrets.eval_guard: site by default; one of site, document.
func TestEvalGuardKey(t *testing.T) {
	c := Default(testDirs(t))
	if c.Secrets.EvalGuard != "site" {
		t.Errorf("default = %q", c.Secrets.EvalGuard)
	}
	l, err := rload(t, "[secrets]\neval_guard = \"Document\"\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.Secrets.EvalGuard != "document" {
		t.Errorf("loaded = %q", l.Config.Secrets.EvalGuard)
	}
	if _, err := rload(t, "[secrets]\neval_guard = \"never\"\n", nil); err == nil || !strings.Contains(err.Error(), "secrets.eval_guard") {
		t.Errorf("a bad value: %v", err)
	}
}

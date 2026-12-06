package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
)

// `secret add` warns, in one line that never repeats the value, when the value is easy to
// guess: short, digits only, or one lowercase word. A user name and the seed of one-time codes
// are not judged, and a long random value draws no warning.
func TestSecretAddWarnsOfAnEasyValue(t *testing.T) {
	for _, c := range []struct {
		name, value string
		extra       []string
		warn        bool
	}{
		{"PIN", "73104429", nil, true},
		{"SHORT", "aB3$kLm9", nil, true},
		{"WORD", "correcthorsebat", nil, true},
		{"KEY", "Rt9+Kept/Value=Zq7&Sauce-42", nil, false},
		{"TWELVE", "aB3$kLm9!xQ2", nil, false},
		{"USER", "ana", []string{"--kind", "username"}, false},
		{"OTP", "otpauth://totp/App:ana?secret=JBSWY3DPEHPK3PXP", []string{"--kind", "totp_seed"}, false},
	} {
		var out, errb bytes.Buffer
		args := append([]string{"secret", "add", c.name, "--domains", "app.test", "--stdin"}, c.extra...)
		if code := runVault(args, reviewVaultEnv(t, c.value+"\n"), &out, &errb); code != 0 {
			t.Fatalf("%s: %d %s", c.name, code, errb.String())
		}
		all := out.String() + errb.String()
		if strings.Contains(all, c.value) {
			t.Errorf("%s: the value was printed:\n%s", c.name, all)
		}
		got := strings.Contains(all, "easy to guess")
		if got != c.warn {
			t.Errorf("%s: warning = %v, want %v:\n%s", c.name, got, c.warn, all)
		}
		if c.warn {
			n := 0
			for _, line := range strings.Split(all, "\n") {
				if strings.Contains(line, "easy to guess") {
					n++
					if !strings.Contains(line, c.name) || !strings.HasPrefix(line, "warning: ") {
						t.Errorf("%s: the warning line: %q", c.name, line)
					}
				}
			}
			if n != 1 {
				t.Errorf("%s: %d warning lines", c.name, n)
			}
		}
	}
}

// `secret strikes` and `secret unlock` are the operator's commands for the strike counts: they
// read and clear the file a running service counts in, and record the unlock in the secret-use
// log.
func TestSecretStrikesAndUnlock(t *testing.T) {
	dirs := testDirs(t)
	getDirs := func() (config.Dirs, error) { return dirs, nil }
	load := func() (config.Config, error) { return config.Default(dirs), nil }
	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runStrikes(args, getDirs, load, &out, &errb)
		return code, out.String() + errb.String()
	}
	if !isStrikesCommand([]string{"secret", "unlock", "X"}) || !isStrikesCommand([]string{"secret", "strikes"}) || isStrikesCommand([]string{"secret", "list"}) {
		t.Fatal("isStrikesCommand")
	}
	if code, out := run("secret", "strikes"); code != 0 || !strings.Contains(out, "no strikes") {
		t.Fatalf("empty: %d %s", code, out)
	}
	st := secretlog.OpenStrikes(dirs.Data)
	for i := 0; i < 3; i++ {
		if _, err := st.Add("PIN", "output", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Add("APP_PASS", "input", time.Now()); err != nil {
		t.Fatal(err)
	}
	code, out := run("secret", "strikes")
	if code != 0 || !strings.Contains(out, "PIN  3 strike(s)") || !strings.Contains(out, "LOCKED") || !strings.Contains(out, "APP_PASS  1 strike(s)") ||
		strings.Count(out, "LOCKED") != 1 {
		t.Fatalf("list: %d %s", code, out)
	}
	if code, out := run("secret", "unlock"); code != 2 {
		t.Fatalf("unlock without a name: %d %s", code, out)
	}
	if code, out := run("secret", "unlock", "pin"); code != 0 || !strings.Contains(out, "cleared: PIN") {
		t.Fatalf("unlock: %d %s", code, out)
	}
	if n, _ := st.Count("PIN"); n != 0 {
		t.Fatalf("count after unlock = %d", n)
	}
	if n, _ := st.Count("APP_PASS"); n != 1 {
		t.Fatalf("the other count changed: %d", n)
	}
	entries, _, err := secretlog.Read(dirs.Logs, 0)
	if err != nil || len(entries) != 1 || entries[0].Action != secretlog.ActionUnlocked || entries[0].Name != "PIN" {
		t.Fatalf("the secret-use log: %+v %v", entries, err)
	}
	if code, out := run("secret", "unlock", "*"); code != 0 || !strings.Contains(out, "cleared: APP_PASS") {
		t.Fatalf("unlock all: %d %s", code, out)
	}
	if code, out := run("secret", "unlock", "PIN"); code != 0 || !strings.Contains(out, "no strikes to clear") {
		t.Fatalf("unlock again: %d %s", code, out)
	}
}

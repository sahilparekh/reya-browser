package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// testOnlyEnv are REYA_BROWSER_* variables only test harnesses read.
var testOnlyEnv = map[string]bool{
	EnvPrefix + "TEST_BROWSERS": true,
}

// TestEveryEnvNameInCodeIsKnown: every REYA_BROWSER_* name spelled out in the program's
// non-test Go code is a setting's variable or listed in extraEnv, so the unknown-variable
// warning (shown by doctor and at startup) never fires for a variable the program reads.
func TestEveryEnvNameInCodeIsKnown(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`REYA_BROWSER_[A-Z0-9_]*[A-Z0-9]`)
	found := map[string]string{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, m := range name.FindAllString(string(b), -1) {
				if _, ok := found[m]; !ok {
					rel, _ := filepath.Rel(root, p)
					found[m] = rel
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(found) == 0 {
		t.Fatal("no REYA_BROWSER_* names found: is the walk looking at the right tree?")
	}
	for n, where := range found {
		if testOnlyEnv[n] {
			continue
		}
		if w := unknownEnvWarnings([]string{n + "=1"}); len(w) > 0 {
			t.Errorf("%s (named in %s) would be warned about as unknown: %s", n, where, w[0])
		}
	}
	for _, n := range []string{ChromePathEnv, VerboseEnv} {
		if w := unknownEnvWarnings([]string{n + "=1"}); len(w) > 0 {
			t.Errorf("%s: %v", n, w)
		}
	}
}

// TestMaxPauseDefault pins hitl.max_pause at 2h, as human-in-the-loop.md and the generated
// configuration reference say.
func TestMaxPauseDefault(t *testing.T) {
	if got := Default(Dirs{}).HITL.MaxPause.Std(); got != 2*time.Hour {
		t.Fatalf("hitl.max_pause default = %s", got)
	}
}

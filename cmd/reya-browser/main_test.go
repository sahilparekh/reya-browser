package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	cases := []struct {
		args     []string
		code     int
		contains string
	}{
		{nil, 0, "Usage:"},
		{[]string{"version"}, 0, "reya-browser dev"},
		{[]string{"help"}, 0, "Commands:"},
		{[]string{"nope"}, 2, "not implemented"},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		code := run(c.args, &out, &errb)
		if code != c.code {
			t.Errorf("%v: exit %d, want %d", c.args, code, c.code)
		}
		if got := out.String() + errb.String(); !strings.Contains(got, c.contains) {
			t.Errorf("%v: output %q missing %q", c.args, got, c.contains)
		}
	}
}

func TestPaths(t *testing.T) {
	t.Setenv("REYA_BROWSER_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if code := run([]string{"paths"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "config.toml") {
		t.Fatalf("unexpected output %q", out.String())
	}
}

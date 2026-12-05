package winpath

import (
	"errors"
	"runtime"
	"testing"
)

func TestCheckLocal(t *testing.T) {
	for _, c := range []struct {
		p  string
		ok bool
	}{
		{`C:\Users\me\file.txt`, true},
		{`c:/Users/me/file.txt`, true},
		{`C:\`, true},
		{`relative\name.txt`, true},
		{`..\up`, true},
		{`C:\a\.\b\..\c`, true},
		{`C:\Users\me\com10.txt`, true},
		{`C:\Users\me\console.log`, true},
		{`/usr/local/file`, true},

		{`\\attacker\share\x`, false},
		{`//attacker/share/x`, false},
		{`\\attacker@SSL\x`, false},
		{`\/attacker/share`, false},
		{`\\?\C:\Users\me\x`, false},
		{`\\.\pipe\name`, false},
		{`//./pipe/name`, false},
		{`\??\C:\x`, false},
		{`C:foo`, false},
		{`C:`, false},
		{`1:\x`, false},
		{`C:\x\file.txt:stream`, false},
		{`C:\x\NUL`, false},
		{`C:\x\nul.txt\y`, false},
		{`C:\x\COM1.pdf`, false},
		{`C:\x\lpt¹.zip`, false},
		{`C:\x\CONOUT$`, false},
		{`C:\x\aux .txt`, false},
		{`C:\x\name.`, false},
		{`C:\x\name \y`, false},
		{"C:\\x\x00", false},
	} {
		err := CheckLocal(c.p)
		if (err == nil) != c.ok {
			t.Errorf("CheckLocal(%q) = %v, want ok=%v", c.p, err, c.ok)
		}
		if err != nil && !errors.Is(err, ErrNotLocal) {
			t.Errorf("CheckLocal(%q) error does not wrap ErrNotLocal", c.p)
		}
	}
}

func TestGuardOnlyOnWindows(t *testing.T) {
	err := Guard(`\\host\share`)
	if (err != nil) != (runtime.GOOS == "windows") {
		t.Errorf("Guard on %s = %v", runtime.GOOS, err)
	}
}

func TestNameProblemAndSafeComponent(t *testing.T) {
	for _, c := range []struct {
		in, safe string
		bad      bool
	}{
		{"report.pdf", "report.pdf", false},
		{"CON", "_CON", true},
		{"nul.txt", "_nul.txt", true},
		{"COM1.pdf", "_COM1.pdf", true},
		{"lpt¹.zip", "_lpt¹.zip", true},
		{"CONOUT$", "_CONOUT$", true},
		{"a<b>.txt", "a_b_.txt", true},
		{"x|y.pdf", "x_y.pdf", true},
		{`q"?.txt`, "q__.txt", true},
		{"s*.bin", "s_.bin", true},
		{"a:b", "a_b", true},
		{"trail. ", "trail", true},
		{"nul. ", "_nul", true},
		{"ctl\x01x", "ctlx", true},
		{"com10", "com10", false},
	} {
		if got := NameProblem(c.in) != ""; got != c.bad {
			t.Errorf("NameProblem(%q) bad=%v, want %v", c.in, got, c.bad)
		}
		s := SafeComponent(c.in)
		if s != c.safe {
			t.Errorf("SafeComponent(%q) = %q, want %q", c.in, s, c.safe)
		}
		if NameProblem(s) != "" {
			t.Errorf("SafeComponent(%q) = %q still has a problem: %s", c.in, s, NameProblem(s))
		}
	}
}

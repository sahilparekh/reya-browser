package proc

import (
	"strings"
	"testing"
)

// TestParsePSLongArgv is 01-KILL-05: `ps -axww` output whose command line is over 4 KB is parsed
// whole, so a --user-data-dir at the very end still matches, including a dir with spaces, and a
// prefix neighbor does not.
func TestParsePSLongArgv(t *testing.T) {
	dir := "/Users/u/Library/Application Support/reya-browser/profiles/work/user-data"
	filler := strings.Repeat("--enable-features=SomeVeryLongFeatureName ", 110) // ~4.7 KB
	long := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome " + filler + "--user-data-dir=" + dir
	out := strings.Join([]string{
		"    1     0 /sbin/launchd",
		"  412     1 /usr/libexec/logd",
		"48213     1 " + long,
		"48220 48213 /Applications/Google Chrome.app/Contents/Frameworks/Helper --type=renderer",
		"48300     1 /Applications/Google Chrome.app/Contents/MacOS/Google Chrome --user-data-dir=" + dir + "2 --no-first-run",
		"48301     1 /bin/sh -c echo --user-data-dir=" + dir + "x",
		"",
	}, "\n")
	if len(long) < 4096 {
		t.Fatalf("test argv too short: %d", len(long))
	}
	procs, err := parsePS([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(procs) != 6 {
		t.Fatalf("parsed %d processes, want 6", len(procs))
	}
	if procs[2].PID != 48213 || procs[2].PPID != 1 || procs[2].Cmdline != long {
		t.Fatalf("long line not parsed whole: pid=%d ppid=%d len=%d", procs[2].PID, procs[2].PPID, len(procs[2].Cmdline))
	}
	if procs[3].PPID != 48213 {
		t.Fatalf("child ppid = %d", procs[3].PPID)
	}
	m := NewDirMatcher(dir)
	var matched []int
	for _, p := range procs {
		if m.Match(p) {
			matched = append(matched, p.PID)
		}
	}
	if len(matched) != 1 || matched[0] != 48213 {
		t.Fatalf("matched %v, want [48213]", matched)
	}
	if d := Descendants(procs, 48213); len(d) != 1 || d[0].PID != 48220 {
		t.Fatalf("descendants = %+v", d)
	}
}

func TestParsePSRejectsGarbage(t *testing.T) {
	if _, err := parsePS([]byte("PID PPID COMMAND\n")); err == nil {
		t.Fatal("header line must be rejected (ps must be run with pid=,ppid=,command=)")
	}
}

func TestMatcherArgs(t *testing.T) {
	m := NewDirMatcher("/data/profiles/work/")
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"chrome", "--user-data-dir=/data/profiles/work"}, true},
		{[]string{"chrome", "--user-data-dir=/data/profiles/work/"}, true},
		{[]string{"chrome", "-user-data-dir=/data/profiles/work"}, true},
		{[]string{"chrome", "--user-data-dir=/data/profiles/work2"}, false},
		{[]string{"chrome", "--user-data-dir=/data/profiles"}, false},
		{[]string{"chrome", "--user-data-dir=/data/profiles/work/sub"}, false},
		{[]string{"chrome", "--user-data-dir", "/data/profiles/work"}, false}, // Chrome ignores the space form
		{[]string{"--user-data-dir=/data/profiles/work"}, false},              // argv[0] is not a switch
		{[]string{"chrome", "--x=--user-data-dir=/data/profiles/work"}, false},
	}
	for _, c := range cases {
		if got := m.Match(Process{Args: c.args}); got != c.want {
			t.Errorf("Match(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

func TestDescendantsChain(t *testing.T) {
	procs := []Process{
		{PID: 0, PPID: 0}, {PID: 1, PPID: 0},
		{PID: 10, PPID: 1}, {PID: 11, PPID: 10}, {PID: 12, PPID: 11}, {PID: 13, PPID: 10},
		{PID: 20, PPID: 1}, {PID: 21, PPID: 20},
	}
	var got []int
	for _, p := range Descendants(procs, 10) {
		got = append(got, p.PID)
	}
	want := []int{11, 13, 12}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

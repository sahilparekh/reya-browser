package proc

import (
	"os"
	"slices"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

// TestListSeesFake checks the real listing: a fake browser and its child appear with exact argv,
// the right parent and a start time, and Info agrees with List.
func TestListSeesFake(t *testing.T) {
	dir := t.TempDir() + "/with space/user-data"
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir, Children: 1})
	procs, err := List()
	if err != nil {
		t.Fatal(err)
	}
	var browser *Process
	for i := range procs {
		if procs[i].PID == fc.PID {
			browser = &procs[i]
		}
	}
	if browser == nil {
		t.Fatalf("fake pid %d not listed", fc.PID)
	}
	if browser.PPID != os.Getpid() {
		t.Errorf("ppid = %d, want %d", browser.PPID, os.Getpid())
	}
	if !slices.Contains(browser.Args, "--user-data-dir="+dir) {
		t.Errorf("args = %q", browser.Args)
	}
	if browser.Start == 0 {
		t.Error("start time unknown")
	}
	if !NewDirMatcher(dir).Match(*browser) {
		t.Error("matcher does not match the fake")
	}
	d := Descendants(procs, fc.PID)
	if len(d) != 1 || d[0].PID != fc.ChildPIDs[0] {
		t.Errorf("descendants = %+v, want child %v", d, fc.ChildPIDs)
	}
	info, err := Info(fc.PID)
	if err != nil {
		t.Fatal(err)
	}
	if !sameInstance(*browser, info) {
		t.Errorf("Info = %+v, List = %+v", info, *browser)
	}
	if _, err := Info(1 << 30); !IsNotFound(err) {
		t.Errorf("Info(huge pid) err = %v, want not found", err)
	}
}

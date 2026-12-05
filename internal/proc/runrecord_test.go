package proc

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

func TestRunRecordsRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), RunRecordSubdir)
	if recs, err := ReadRunRecords(dir); err != nil || len(recs) != 0 {
		t.Fatalf("missing dir: %v %v", recs, err)
	}
	r := RunRecord{Session: "s_ab12", PID: 123, PGID: 123, ProcStart: 99, UserDataDir: "/d/work",
		Engine: "chrome", Exe: "/chrome", DaemonPID: 7, StartedAt: time.Unix(1700000000, 0).UTC(), Owned: true}
	if err := WriteRunRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	if m := permtest.Perm(t, filepath.Join(dir, "s_ab12.json")); m != 0o600 {
		t.Errorf("perm = %o", m)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := ReadRunRecords(dir)
	if err == nil {
		t.Error("corrupt record not reported")
	}
	if len(recs) != 1 || recs[0] != r {
		t.Fatalf("got %+v", recs)
	}
	if err := RemoveRunRecord(dir, "s_ab12"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRunRecord(dir, "s_ab12"); err != nil {
		t.Fatalf("second remove: %v", err)
	}
	for _, bad := range []string{"", "../x", "a/b", "..", ".hidden"} {
		if err := WriteRunRecord(dir, RunRecord{Session: bad}); err == nil {
			t.Errorf("session %q accepted", bad)
		}
	}
}

func TestLiveProcess(t *testing.T) {
	dir := t.TempDir()
	fc := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir})
	info, err := Info(fc.PID)
	if err != nil {
		t.Fatal(err)
	}
	r := RunRecord{Session: "s1", PID: fc.PID, ProcStart: info.Start, UserDataDir: dir}
	if _, ok := LiveProcess(r); !ok {
		t.Fatal("live fake not recognised")
	}
	if _, ok := LiveProcess(RunRecord{PID: fc.PID, ProcStart: info.Start + 1, UserDataDir: dir}); ok {
		t.Error("start-time mismatch accepted")
	}
	if _, ok := LiveProcess(RunRecord{PID: fc.PID, UserDataDir: t.TempDir()}); ok {
		t.Error("other dir accepted")
	}
	if _, ok := LiveProcess(RunRecord{PID: 1, UserDataDir: dir}); ok {
		t.Error("pid 1 accepted")
	}
}

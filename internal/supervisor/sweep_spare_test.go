package supervisor

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/proc"
)

// A stray in a spared directory is left running.
func TestSweepSparesBusyDirectoriesFromTheStrayPass(t *testing.T) {
	root := t.TempDir()
	spared := filepath.Join(root, "profiles", "held", "user-data")
	stray := filepath.Join(root, "profiles", "loose", "user-data")
	keep := bystander(t, spared)
	gone := bystander(t, stray)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := SweepOrphans(ctx, SweepOptions{Roots: []string{root}, Spare: []string{spared}})
	if err != nil {
		t.Fatal(err)
	}
	if !alive(keep) {
		t.Errorf("the sweep ended %d in a spared directory (%+v)", keep, res)
	}
	if left := remaining(t, stray); len(left) != 0 || alive(gone) {
		t.Errorf("the stray in an unspared directory survived: %v (%+v)", left, res)
	}
	for _, r := range res.Reaped {
		if r.UserDataDir == spared {
			t.Errorf("reaped a spared directory: %+v", r)
		}
	}
}

// A record of a dead daemon whose directory is spared keeps its browser and its record; the
// same sweep without the spare ends that browser, so the fixture is a real target.
func TestSweepSparesBusyDirectoriesFromTheRecordPass(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	pid, udd := stranded(t, runDir, root)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := SweepOrphans(ctx, SweepOptions{RunDir: runDir, Roots: []string{root}, Spare: []string{udd}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Reaped) != 0 || len(res.StaleRecords) != 0 {
		t.Errorf("result = %+v", res)
	}
	if !alive(pid) {
		t.Errorf("the sweep ended %d in a spared directory", pid)
	}
	if recs, _ := proc.ReadRunRecords(filepath.Join(runDir, proc.RunRecordSubdir)); len(recs) != 1 {
		t.Errorf("records = %+v, want the spared one kept", recs)
	}

	res, err = SweepOrphans(ctx, SweepOptions{RunDir: runDir, Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Reaped) != 1 || !res.Reaped[0].Report.ConfirmedGone || alive(pid) {
		t.Errorf("without the spare the browser was not ended: %+v (alive %v)", res, alive(pid))
	}
}

package launcher

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// A process of the browser's group is reported as still running when it was looked at and has
// no exit code, or could not be looked at at all; as finishing when its exit code is set but it
// has not terminated (a process whose termination has begun but not finished runs nothing, and
// may still hold its files). One that has terminated but is still listed (its object kept by an
// open handle, ours included) counts as gone, as does a pid that names no process or now names
// another one.
func TestGroupState(t *testing.T) {
	alive := groupProcess{PID: 10, Opened: true, InJob: true}
	exiting := groupProcess{PID: 12, Opened: true, InJob: true, Exited: true}
	cases := []struct {
		name                     string
		in                       []groupProcess
		wantRunning, wantExiting []int
	}{
		{"none", nil, nil, nil},
		{"running", []groupProcess{alive}, []int{10}, nil},
		{"signalled", []groupProcess{{PID: 11, Opened: true, InJob: true, Signalled: true}}, nil, nil},
		{"exit code set, not yet signalled", []groupProcess{exiting}, nil, []int{12}},
		{"terminated, still listed because a handle is open", []groupProcess{{PID: 13, Opened: true, InJob: true, Signalled: true, Exited: true}}, nil, nil},
		{"no such pid", []groupProcess{{PID: 14, NotFound: true}}, nil, nil},
		{"pid reused by a process outside the job", []groupProcess{{PID: 15, Opened: true}}, nil, nil},
		{"not openable", []groupProcess{{PID: 16}}, []int{16}, nil},
		{"held open and listed: reported once", []groupProcess{alive, alive, exiting, exiting}, []int{10}, []int{12}},
		{"seen running and exiting in one look: running", []groupProcess{exiting, {PID: 12, Opened: true, InJob: true}}, []int{12}, nil},
		{"mixed", []groupProcess{
			{PID: 1, Opened: true, InJob: true, Signalled: true},
			alive,
			{PID: 2, NotFound: true},
			{PID: 3, Opened: true, InJob: true},
			exiting,
		}, []int{10, 3}, []int{12}},
	}
	for _, c := range cases {
		running, finishing := groupState(c.in)
		if !slices.Equal(running, c.wantRunning) || !slices.Equal(finishing, c.wantExiting) {
			t.Errorf("%s: groupState = %v, %v; want %v, %v", c.name, running, finishing, c.wantRunning, c.wantExiting)
		}
	}
}

// The close trace says, in the incomplete-close message, whether the browser was asked to close,
// answered, closed its connection, was given more time, and when its processes were ended.
func TestCloseTraceString(t *testing.T) {
	start := time.Now()
	cases := []struct {
		name string
		in   closeTrace
		want string
	}{
		{"no close ran", closeTrace{}, ""},
		{"forced", closeTrace{start: start, ended: time.Millisecond},
			"close: Browser.close not sent (forced close), its processes were ended after 1ms"},
		{"graceful ran out with the connection open", closeTrace{start: start, requested: true, answered: 30 * time.Millisecond, ended: 5 * time.Second},
			"close: Browser.close answered after 30ms, the connection stayed open, its processes were ended after 5s"},
		{"shutting down, given more time", closeTrace{start: start, requested: true, answered: 30 * time.Millisecond,
			connEnded: 1500 * time.Millisecond, extended: 5 * time.Second, ended: 10 * time.Second},
			"close: Browser.close answered after 30ms, the connection ended after 1.5s, given 5s more to finish its shutdown, its processes were ended after 10s"},
		{"no answer", closeTrace{start: start, requested: true, answered: 5 * time.Second, answerErr: errors.New("timed out")},
			"close: Browser.close not answered after 5s (timed out), the connection stayed open, its processes were not ended before the main process exited"},
	}
	for _, c := range cases {
		if got := c.in.String(); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// A browser that has answered Browser.close and closed its end of the pipe is writing out its
// profile: when the grace period runs out then, it is given one more instead of being ended in
// the middle of those writes. The fake exits 2.5 s after the request, up to a second later in a
// race build (whose runtime pauses at exit): after the 2 s grace period, within the 2 s more.
func TestCloseWaitsForABrowserThatIsShuttingDown(t *testing.T) {
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{ShutdownDelay: 2500 * time.Millisecond}))
	rep, err := b.Close(context.Background(), CloseOptions{GraceTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if rep.EndedBy != proc.EndedByBrowser || rep.Exit.Code != 0 || !rep.ConfirmedGone {
		t.Errorf("report = %+v, want ended by the browser with code 0", rep)
	}
	if b.trace.connEnded == 0 || b.trace.extended == 0 || b.trace.ended != 0 {
		t.Errorf("trace = %s, want the connection ended and more time given, nothing ended", b.trace)
	}
}

// A browser that keeps its pipe open past the grace period gets no more time.
func TestCloseGivesNoMoreTimeToABrowserThatIgnoresClose(t *testing.T) {
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{IgnoreClose: true}))
	rep, err := b.Close(context.Background(), CloseOptions{GraceTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if rep.EndedBy == proc.EndedByBrowser || b.trace.extended != 0 || b.trace.ended == 0 {
		t.Errorf("report = %+v, trace = %s; want the browser ended without more time", rep, b.trace)
	}
}

// waitGroup stops as soon as the group is gone; once nothing of it runs any more, it waits
// finishingGrace (counted from the last look that saw a process running) for the processes
// still finishing their termination and then stops; a process that keeps running is waited for
// until the deadline.
func TestWaitGroup(t *testing.T) {
	running := groupProcess{PID: 7, Opened: true, InJob: true}
	exiting := groupProcess{PID: 7, Opened: true, InJob: true, Exited: true}
	gone := groupProcess{PID: 7, NotFound: true}
	// script returns a look that reports each state for its duration in turn, then the last.
	script := func(steps ...any) func() ([]groupProcess, error) {
		var start time.Time // set by the first look: the cases run later than this table is built
		return func() ([]groupProcess, error) {
			if start.IsZero() {
				start = time.Now()
			}
			at := time.Since(start)
			for i := 0; i+1 < len(steps); i += 2 {
				d := steps[i+1].(time.Duration)
				if at < d {
					return []groupProcess{steps[i].(groupProcess)}, nil
				}
				at -= d
			}
			return []groupProcess{steps[len(steps)-1].(groupProcess)}, nil
		}
	}
	cases := []struct {
		name                     string
		look                     func() ([]groupProcess, error)
		budget                   time.Duration
		wantRunning, wantExiting []int
		atLeast, atMost          time.Duration
	}{
		{"gone at once", script(gone), 10 * time.Second, nil, nil, 0, time.Second},
		{"terminates while finishing", script(exiting, 500*time.Millisecond, gone), 10 * time.Second, nil, nil,
			400 * time.Millisecond, finishingGrace},
		{"keeps finishing", script(exiting), 10 * time.Second, nil, []int{7}, finishingGrace, finishingGrace + time.Second},
		{"stops after running a while", script(running, time.Second, exiting), 10 * time.Second, nil, []int{7},
			time.Second + finishingGrace, time.Second + finishingGrace + time.Second},
		{"keeps running", script(running), time.Second, []int{7}, nil, time.Second, 2 * time.Second},
		{"finishing past the deadline", script(exiting), time.Second, nil, []int{7}, time.Second, 2 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			r, f, err := waitGroup(c.look, start.Add(c.budget))
			took := time.Since(start)
			if err != nil || !slices.Equal(r, c.wantRunning) || !slices.Equal(f, c.wantExiting) {
				t.Errorf("waitGroup = %v, %v, %v; want %v, %v", r, f, err, c.wantRunning, c.wantExiting)
			}
			if took < c.atLeast || took > c.atMost {
				t.Errorf("waitGroup took %s, want %s to %s", took, c.atLeast, c.atMost)
			}
		})
	}
}

// A close not confirmed gone is complete with its cleanup deferred only when nothing of the
// browser may still run: no process of the group is running, the group could be looked at, the
// main process is reaped or itself finishing, and the sweep confirmed the rest gone or found only
// processes finishing their termination.
func TestDeferredCleanup(t *testing.T) {
	const main = 100
	exitingSweep := &proc.Report{PIDs: []proc.KilledProcess{{PID: 7, Gone: true}, {PID: 8, Exiting: true}}}
	aliveSweep := &proc.Report{PIDs: []proc.KilledProcess{{PID: 8, Exiting: true}, {PID: 9}}}
	cases := []struct {
		name      string
		reaped    bool
		running   []int
		finishing []int
		groupErr  error
		sweepOK   bool
		sweep     *proc.Report
		want      []int
	}{
		{"group finishing, sweep confirmed", true, nil, []int{5}, nil, true, &proc.Report{ConfirmedGone: true}, []int{5}},
		{"main finishing", false, nil, []int{main, 5}, nil, true, &proc.Report{ConfirmedGone: true}, []int{main, 5}},
		{"sweep found only finishing", true, nil, nil, nil, false, exitingSweep, []int{8}},
		{"both", true, nil, []int{5}, nil, false, exitingSweep, []int{5, 8}},
		{"one still running", true, []int{6}, []int{5}, nil, true, &proc.Report{ConfirmedGone: true}, nil},
		{"main neither reaped nor finishing", false, nil, []int{5}, nil, true, &proc.Report{ConfirmedGone: true}, nil},
		{"group not looked at", true, nil, []int{5}, errors.New("listing failed"), true, nil, nil},
		{"sweep found one alive", true, nil, []int{5}, nil, false, aliveSweep, nil},
		{"sweep skipped", true, nil, []int{5}, nil, false, nil, nil},
		{"nothing finishing", true, nil, nil, nil, false, &proc.Report{}, nil},
	}
	for _, c := range cases {
		got := deferredCleanup(main, c.reaped, c.running, c.finishing, c.groupErr, c.sweepOK, c.sweep)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: deferredCleanup = %v, want %v", c.name, got, c.want)
		}
	}
}

// finishingPID stands for a process of the browser that is still finishing its termination.
const finishingPID = 1<<22 - 3

// A close whose browser has stopped, but some of whose processes are still finishing their
// termination after finishingGrace, succeeds: no error, the report says the cleanup is deferred
// and which processes were finishing, and the profile is kept (RemoveProfile refuses too). A later
// Close that still finds them finishing says the same; one that finds them gone confirms the
// browser gone and removes the profile.
func TestCloseDefersCleanupForProcessesFinishingTheirTermination(t *testing.T) {
	t.Parallel()
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{}))
	var finished atomic.Bool
	b.p.testGroup = func() ([]groupProcess, error) {
		if finished.Load() {
			return nil, nil
		}
		return []groupProcess{{PID: finishingPID, Opened: true, InJob: true, Exited: true}}, nil
	}
	start := time.Now()
	rep, err := b.Close(context.Background(), CloseOptions{})
	took := time.Since(start)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !rep.CleanupDeferred || rep.ConfirmedGone || rep.RemovedUserDataDir || !slices.Equal(rep.Finishing, []int{finishingPID}) {
		t.Fatalf("report = %+v, want the cleanup deferred for %d, not confirmed gone, profile kept", rep, finishingPID)
	}
	if rep.EndedBy != proc.EndedByBrowser {
		t.Errorf("ended by %q, want the browser", rep.EndedBy)
	}
	if took < finishingGrace || took > finishingGrace+15*time.Second {
		t.Errorf("Close took %s, want about %s", took, finishingGrace)
	}
	if !dirExists(b.UserDataDir()) {
		t.Fatal("the profile was removed while a process of the browser was still finishing its termination")
	}
	if _, err := b.RemoveProfile(); action.CodeOf(err) != CodeCloseIncomplete {
		t.Errorf("RemoveProfile: %v, want %s", err, CodeCloseIncomplete)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	rep, err = b.Close(ctx, CloseOptions{Kill: true})
	cancel()
	if err != nil || !rep.CleanupDeferred || rep.ConfirmedGone || !dirExists(b.UserDataDir()) {
		t.Fatalf("a later Close while still finishing: %+v, %v; want still deferred, no error, profile kept", rep, err)
	}

	finished.Store(true)
	rep, err = b.Close(context.Background(), CloseOptions{Kill: true})
	if err != nil || !rep.ConfirmedGone || rep.CleanupDeferred || len(rep.Finishing) != 0 || !rep.RemovedUserDataDir {
		t.Fatalf("a later Close once they are gone: %+v, %v; want confirmed gone, profile removed", rep, err)
	}
	if dirExists(b.UserDataDir()) {
		t.Error("the profile is still there")
	}
}

// A process of the browser that still runs after it was ended keeps the close incomplete:
// BROWSER_CLOSE_INCOMPLETE, no deferred cleanup, the profile kept.
func TestCloseWithAProcessStillRunningIsIncomplete(t *testing.T) {
	t.Parallel()
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{}))
	var running atomic.Bool
	b.p.testGroup = func() ([]groupProcess, error) {
		if running.Load() {
			return []groupProcess{{PID: finishingPID, Opened: true, InJob: true}}, nil
		}
		return []groupProcess{{PID: finishingPID, Opened: true, InJob: true, Exited: true}}, nil
	}
	if rep, err := b.Close(context.Background(), CloseOptions{}); err != nil || !rep.CleanupDeferred {
		t.Fatalf("Close: %+v, %v", rep, err)
	}
	// Seen running again (as a process the first look could not tell apart would be): the
	// look again within its budget reports the close incomplete.
	running.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	rep, err := b.Close(ctx, CloseOptions{Kill: true})
	cancel()
	if action.CodeOf(err) != CodeCloseIncomplete || rep.CleanupDeferred || rep.ConfirmedGone || len(rep.Finishing) != 0 {
		t.Fatalf("Close: %+v, %v; want %s and no deferred cleanup", rep, err, CodeCloseIncomplete)
	}
	if !dirExists(b.UserDataDir()) {
		t.Error("the profile was removed while a process of the browser may still run")
	}
	running.Store(false)
}

func dirExists(dir string) bool {
	_, err := os.Lstat(dir)
	return err == nil
}

// A browser that ignores Browser.close until its close's time is up is ended at the very end of
// that time, and the close still confirms it gone: what comes after the kill (the wait for its
// group, the sweep, the removal of its profile) has time of its own, not what is left of the
// close's.
func TestCloseForcedAtTheEndOfItsTimeConfirmsGone(t *testing.T) {
	t.Parallel()
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{IgnoreClose: true}))
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	rep, err := b.Close(ctx, CloseOptions{})
	took := time.Since(start)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if rep.EndedBy != proc.EndedBySIGKILL || !rep.ConfirmedGone || rep.CleanupDeferred || !rep.RemovedUserDataDir {
		t.Errorf("report = %+v, want ended by SIGKILL, confirmed gone, profile removed", rep)
	}
	if b.trace.ended < 400*time.Millisecond {
		t.Errorf("trace = %s, want the processes ended once the close's time was up", b.trace)
	}
	if took > 15*time.Second {
		t.Errorf("Close took %s", took)
	}
}

// Processes of the browser that are still finishing their termination when the wait for its
// group ends, but have finished by the time the sweep is done, are gone: the close looks at the
// group once more and confirms the browser gone, rather than deferring the cleanup to a later
// close.
func TestCloseConfirmsGoneWhatFinishedDuringTheSweep(t *testing.T) {
	t.Parallel()
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{}))
	b.p.testGroup = func() ([]groupProcess, error) {
		if b.p.testDrains.Load() > 1 {
			return nil, nil // the look after the sweep: every process has finished
		}
		return []groupProcess{
			{PID: b.p.pid, Opened: true, InJob: true, Exited: true},
			{PID: finishingPID, Opened: true, InJob: true, Exited: true},
		}, nil
	}
	rep, err := b.Close(context.Background(), CloseOptions{})
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !rep.ConfirmedGone || rep.CleanupDeferred || len(rep.Finishing) != 0 || !rep.RemovedUserDataDir {
		t.Fatalf("report = %+v, want confirmed gone and the profile removed", rep)
	}
	if rep.EndedBy != proc.EndedByBrowser || b.p.testDrains.Load() != 2 {
		t.Errorf("report = %+v after %d looks at the group, want ended by the browser after two", rep, b.p.testDrains.Load())
	}
	if dirExists(b.UserDataDir()) {
		t.Error("the profile is still there")
	}
}

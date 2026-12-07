package launcher

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// CodeCloseIncomplete means some of the browser's processes could not be
// confirmed gone after Close.
const CodeCloseIncomplete action.Code = "BROWSER_CLOSE_INCOMPLETE"

// CloseOptions configures Close.
type CloseOptions struct {
	// Force skips Browser.close and starts with SIGTERM.
	Force bool
	// Kill skips Browser.close and SIGTERM and sends SIGKILL at once (for a
	// browser that stopped answering).
	Kill bool
	// GraceTimeout, TermTimeout and KillTimeout bound the waits after
	// Browser.close, SIGTERM and SIGKILL. Zero means the defaults.
	GraceTimeout time.Duration
	TermTimeout  time.Duration
	KillTimeout  time.Duration
	// KeepUserDataDir keeps an ephemeral profile (for a relaunch into it).
	KeepUserDataDir bool
}

// CloseReport says how the browser ended and what was cleaned up.
type CloseReport struct {
	PID int `json:"pid"`
	// EndedBy is how the main process ended: proc.EndedByBrowser (on its
	// own, or after Browser.close), proc.EndedBySIGTERM or
	// proc.EndedBySIGKILL. When the main process was reaped only after
	// Close stopped waiting for it, it is the step that first ended it. Empty
	// while the main process is not reaped.
	EndedBy proc.EndedBy `json:"ended_by,omitempty"`
	// AlreadyExited is true when the process had ended before Close.
	AlreadyExited bool `json:"already_exited,omitempty"`
	// Exit is the main process's exit (zero if it could not be ended).
	Exit Exit `json:"exit"`
	// Sweep is the leftover-process sweep by user-data-dir, if it ran.
	Sweep *proc.Report `json:"sweep,omitempty"`
	// SweepSkipped explains why the sweep did not run.
	SweepSkipped string `json:"sweep_skipped,omitempty"`
	// ConfirmedGone is true when the main process was reaped and the sweep
	// confirmed nothing of the profile is left (on Windows, also when the
	// browser's job object holds no process). It is false whenever the
	// sweep did not run (see SweepSkipped).
	ConfirmedGone bool `json:"confirmed_gone"`
	// RemovedUserDataDir is true when the profile directory was removed.
	RemovedUserDataDir bool `json:"removed_user_data_dir,omitempty"`
	// CleanupDeferred is true when the browser has stopped but is not confirmed gone only because
	// some of its processes were still finishing their termination when Close stopped waiting
	// (on Windows: exit code set, handle not yet signalled; this never happens elsewhere). None of
	// them runs any more, so the close succeeded (Close returns no error), but they may still
	// hold files of the profile: the profile directory is kept, and a later Close that finds them
	// gone confirms the browser gone and removes it (when it is due). ConfirmedGone stays false
	// meanwhile, so nothing treats the profile as free.
	CleanupDeferred bool `json:"cleanup_deferred,omitempty"`
	// Finishing lists the processes that were still finishing their termination (with
	// CleanupDeferred).
	Finishing []int `json:"finishing,omitempty"`
}

// How long Close waits for the browser's processes once they have been ended. These are the only
// constants of that wait.
const (
	// groupDrainTimeout bounds how long Close waits for the browser's process group to be
	// confirmed gone after it was ended (on Windows, every process of its job; elsewhere a no-op)
	// while some process of it still runs. Ending a process is asynchronous, and on Windows it
	// cannot exit until its pending I/O has completed or been cancelled.
	groupDrainTimeout = 15 * time.Second
	// finishingGrace is how long Close waits, once no process of the browser runs any more, for
	// the last ones to finish their termination (on Windows: exit code set, handle not yet
	// signalled). A process in that state runs no code; what is left is the kernel's teardown
	// (its handles, file locks and memory), which can take many seconds on a loaded machine with
	// an on-access scanner. After this grace Close stops waiting and reports the close complete,
	// with the profile's cleanup deferred (CloseReport.CleanupDeferred).
	finishingGrace = 2500 * time.Millisecond
	// groupPoll is how often the group is looked at while Close waits for it.
	groupPoll = 50 * time.Millisecond
)

// Close ends the browser and cleans up after it: Browser.close (unless Force
// or Kill), then SIGTERM and SIGKILL to its process group while the main
// process is still unreaped, then a sweep of processes started with this
// user-data-dir (when it lies in a managed root), then removal of the profile
// directory if it is ephemeral and everything is confirmed gone.
//
// ctx bounds the polite steps; once it ends, Close goes straight to SIGKILL
// and still finishes the cleanup. Close may be called more than once. Once a
// close has confirmed the browser gone, later calls return its report. While
// none has, a later call ends nothing new but looks again (for up to
// groupDrainTimeout, or until ctx ends): a process that was still finishing
// its termination may have finished since, and then the profile is cleaned up
// and the report says the browser is gone. The error is non-nil only when the
// browser could not be confirmed gone and some process of it may still run: a
// browser whose every remaining process has stopped and is only finishing its
// termination is reported with CleanupDeferred and no error (see
// finishingGrace), and its profile is cleaned up by a later Close.
func (b *Browser) Close(ctx context.Context, o CloseOptions) (CloseReport, error) {
	b.closeMu.Lock()
	defer b.closeMu.Unlock()
	if b.closeReport != nil {
		if b.closeReport.ConfirmedGone {
			return *b.closeReport, b.closeErr
		}
		rep := *b.closeReport
		rep.Sweep, rep.SweepSkipped = nil, ""
		budget := groupDrainTimeout
		if dl, ok := ctx.Deadline(); ok {
			budget = max(min(budget, time.Until(dl)), 0)
		}
		if ctx.Err() != nil {
			budget = 0
		}
		return b.confirm(ctx, o, rep, budget, true)
	}
	b.closing.Store(true)
	b.p.requested.Store(true)
	rep := CloseReport{PID: b.p.pid}

	select {
	case <-b.p.done:
		rep.AlreadyExited = true
		rep.EndedBy = proc.EndedByBrowser
	default:
		rep.EndedBy = b.stop(ctx, o)
	}
	b.endedBy = rep.EndedBy
	_ = b.conn.Close()
	return b.confirm(ctx, o, rep, groupDrainTimeout, false)
}

// confirm finishes a close once the main process has been ended (or found ended): it confirms
// the process group gone, waiting up to budget, reads the main process's exit, sweeps the
// profile, removes it when that is due, and records the report. again says an earlier close
// could not confirm the browser gone and this one looks again.
//
// The group (on Windows, the job and the handles of its processes) is released only once it is
// confirmed gone, so a later close can look at the same processes again.
func (b *Browser) confirm(ctx context.Context, o CloseOptions, rep CloseReport, budget time.Duration, again bool) (CloseReport, error) {
	start := time.Now()
	rep.CleanupDeferred, rep.Finishing = false, nil
	// On Windows, every process the browser started is in its job: end what is left and wait
	// for the job to empty (a no-op elsewhere). This runs before the main process's state is
	// read, since ending the job may be what lets it exit.
	running, finishing, groupErr := b.p.drain(budget)
	left := len(running) + len(finishing)
	switch {
	case again && left == 0 && groupErr == nil:
		b.p.waitDone(budget - time.Since(start))
	case len(running) == 0 && groupErr == nil && !slices.Contains(finishing, b.p.pid):
		// The main process has terminated: let its reap land.
		b.p.waitDone(2 * time.Second)
	}
	reaped := b.settle(&rep, left == 0 && groupErr == nil, false)

	// The sweep and the removal always run to the end, even when ctx has
	// ended: leaving them half done is worse than a late return.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	sweepOK := b.sweep(sctx, &rep)
	if groupErr == nil && (!reaped || left > 0) {
		// The group was last looked at before the sweep, which can take seconds on a loaded
		// machine: processes that were finishing their termination then (the main process among
		// them) may have finished since. One more look, so a browser whose every process has
		// exited is reported gone rather than left to a later close.
		wasReaped := reaped
		running, finishing, groupErr = b.p.drain(0)
		left = len(running) + len(finishing)
		if left == 0 && groupErr == nil && !wasReaped {
			b.p.waitDone(2 * time.Second)
		}
		reaped = b.settle(&rep, left == 0 && groupErr == nil, wasReaped)
	}
	if !sweepOK && reaped && left == 0 && groupErr == nil && rep.Sweep != nil && rep.Sweep.OnlyExiting() {
		// The sweep found only processes finishing their termination, and the group is gone
		// now: sweep once more, within the sweep's own time, to see whether they have finished
		// too. Its answer is kept only when it confirms them gone.
		next := rep
		next.Sweep, next.SweepSkipped = nil, ""
		if b.sweep(sctx, &next) {
			rep.Sweep, rep.SweepSkipped, sweepOK = next.Sweep, next.SweepSkipped, true
		}
	}
	rep.ConfirmedGone = reaped && sweepOK && left == 0 && groupErr == nil
	if !rep.ConfirmedGone {
		rep.Finishing = deferredCleanup(b.p.pid, reaped, running, finishing, groupErr, sweepOK, rep.Sweep)
		rep.CleanupDeferred = len(rep.Finishing) > 0
		if rep.CleanupDeferred && !reaped {
			// The main process has stopped; it was ended by the first step that ended the group.
			rep.EndedBy = cmp.Or(b.endedBy, b.trace.endedAs)
		}
	}
	if rep.ConfirmedGone && b.removeUDD && !o.KeepUserDataDir {
		if err := b.removeProfile(); err != nil {
			b.log.Warn("could not remove the ephemeral profile", "dir", b.udd, "err", err)
		} else {
			rep.RemovedUserDataDir = true
		}
	}

	var err error
	switch {
	case rep.CleanupDeferred:
		if !again {
			ds := make([]string, 0, len(rep.Finishing))
			for _, pid := range rep.Finishing {
				ds = append(ds, describePID(pid))
			}
			b.log.Warn("the browser has stopped, but some of its processes are still finishing their termination: removing its profile is deferred until they are gone",
				"pid", b.p.pid, "finishing", strings.Join(ds, ", "), "dir", b.udd, "close", b.trace.String())
		}
	case !rep.ConfirmedGone:
		msg := fmt.Sprintf("the browser (pid %d) could not be confirmed gone", b.p.pid)
		if runtime.GOOS == "windows" {
			msg += closeDetail(reaped, b.p.reapDiagnosis(), rep, append(slices.Clone(running), finishing...), groupErr)
			if t := b.trace.String(); t != "" {
				msg += " [" + t + "]"
			}
		}
		err = action.New(CodeCloseIncomplete, msg,
			"Some browser processes may still run. Close the session again with force, or end the processes that use "+b.udd+".")
	}
	b.log.Info("browser closed", "pid", b.p.pid, "ended_by", rep.EndedBy, "exit", rep.Exit.String(),
		"confirmed_gone", rep.ConfirmedGone, "cleanup_deferred", rep.CleanupDeferred,
		"removed_profile", rep.RemovedUserDataDir, "looked_again", again)
	b.closeReport, b.closeErr = &rep, err
	return rep, err
}

// settle reads whether the main process has been reaped and records its exit in rep. Once it
// is reaped and groupGone (every process of its group confirmed gone), the group is released.
// settled says an earlier call already found it reaped.
func (b *Browser) settle(rep *CloseReport, groupGone, settled bool) bool {
	exit, reaped := b.p.exitInfo()
	if !reaped {
		rep.EndedBy = ""
		return false
	}
	if !settled {
		rep.Exit = exit
		rep.EndedBy = b.endedBy
		if rep.EndedBy == "" {
			// stop gave up waiting after ending the group, and the main process was reaped
			// later (on Windows, it was still finishing its termination): it was ended by the
			// first step that ended the group.
			rep.EndedBy = b.trace.endedAs
		}
		b.p.stopStderr()
	}
	if groupGone {
		b.p.releaseGroup()
	}
	return true
}

// closeDetail says why a close was not confirmed: whether the main process was reaped (and, if
// not, the state it is in), which of the browser's processes were not seen to exit (pid, image
// name and Chrome process type), and what the user-data-dir sweep found.
func closeDetail(reaped bool, mainState string, rep CloseReport, leftover []int, groupErr error) string {
	var parts []string
	if !reaped {
		d := "the main process was not reaped"
		if mainState != "" {
			d += " (" + mainState + ")"
		}
		parts = append(parts, d)
	}
	if groupErr != nil {
		parts = append(parts, groupErr.Error())
	}
	if len(leftover) > 0 {
		var ds []string
		for _, pid := range leftover {
			d := describePID(pid)
			if n := terminationNote(pid); n != "" {
				d += " (" + n + ")"
			}
			ds = append(ds, d)
		}
		parts = append(parts, "not seen to exit: "+strings.Join(ds, ", "))
	}
	switch {
	case rep.SweepSkipped != "":
		parts = append(parts, "sweep: "+rep.SweepSkipped)
	case rep.Sweep != nil && !rep.Sweep.ConfirmedGone:
		var ds []string
		for _, kp := range rep.Sweep.PIDs {
			if !kp.Gone {
				d := describePID(kp.PID)
				if kp.Note != "" {
					d += " (" + kp.Note + ")"
				}
				ds = append(ds, d)
			}
		}
		parts = append(parts, "sweep found still alive: "+strings.Join(ds, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, "; ")
}

// groupProcess is what one look at a process of the browser's group found (on Windows, a
// process its job lists or one held open from an earlier listing).
type groupProcess struct {
	PID int
	// Opened says the process could be looked at. NotFound says no process has the pid any
	// more. A process neither opened nor known to be gone (access denied, say) is not confirmed.
	Opened, NotFound bool
	// InJob is false when the process opened is not the browser's (the pid now names another).
	InJob bool
	// Signalled says the process has terminated: its handle is signalled. A terminated process
	// has freed its resources and closed its handles, but its object, and its place in the job's
	// list, lives on while anything (this process included) holds a handle to it: it runs nothing
	// and holds no file, so it counts as gone.
	Signalled bool
	// Exited says the process's exit code is set. That alone is not termination: the code is set
	// as soon as termination begins, and a thread still inside the kernel (waiting for I/O a
	// driver has not completed) keeps the process, and the files it has open, until it returns.
	// Only a signalled handle says the process is gone.
	Exited bool
}

// groupState sorts the processes that are not confirmed gone. finishing are those opened, still
// the browser's, not terminated, with their exit code set: they run nothing any more and only
// their termination is unfinished. running are the rest: each one opened, still the browser's
// and without an exit code, or one that could not be looked at at all. A process seen in both
// states in one look counts as running.
func groupState(ps []groupProcess) (running, finishing []int) {
	for _, p := range ps {
		switch {
		case p.NotFound:
		case p.Opened && (p.Signalled || !p.InJob):
		case p.Opened && p.Exited:
			if !slices.Contains(finishing, p.PID) {
				finishing = append(finishing, p.PID)
			}
		default:
			if !slices.Contains(running, p.PID) {
				running = append(running, p.PID)
			}
		}
	}
	finishing = slices.DeleteFunc(finishing, func(pid int) bool { return slices.Contains(running, pid) })
	if len(finishing) == 0 {
		finishing = nil
	}
	return running, finishing
}

// waitGroup looks at the browser's group (look) until every process of it is gone, the deadline
// passes, or no process of it has run for finishingGrace: once each one left has its exit code
// set, it waits that long for their termination to finish and then stops. It returns what the
// last look found; an error from look ends the wait at once.
func waitGroup(look func() ([]groupProcess, error), deadline time.Time) (running, finishing []int, err error) {
	var stopped time.Time // when the last look with a running process was followed by one without
	for {
		seen, err := look()
		running, finishing = groupState(seen)
		if err != nil || len(running)+len(finishing) == 0 {
			return running, finishing, err
		}
		now := time.Now()
		switch {
		case len(running) > 0:
			stopped = time.Time{}
		case stopped.IsZero():
			stopped = now
		}
		if !now.Before(deadline) || (!stopped.IsZero() && now.Sub(stopped) >= finishingGrace) {
			return running, finishing, nil
		}
		time.Sleep(min(groupPoll, max(time.Until(deadline), time.Millisecond)))
	}
}

// deferredCleanup decides whether a close that could not confirm the browser gone is complete
// all the same, with the profile's cleanup deferred: nothing of the browser runs any more, and
// what keeps it from being confirmed gone is only processes still finishing their termination
// (in its group, or found by the sweep). It returns those processes, or nil when the close is
// incomplete: some process may still run, the group could not be looked at, the main process is
// neither reaped nor finishing, or the sweep did not run or found a process still alive.
func deferredCleanup(mainPID int, reaped bool, running, finishing []int, groupErr error, sweepOK bool, sweep *proc.Report) []int {
	if groupErr != nil || len(running) > 0 || (!reaped && !slices.Contains(finishing, mainPID)) {
		return nil
	}
	out := slices.Clone(finishing)
	switch {
	case sweep != nil && sweep.OnlyExiting():
		for _, kp := range sweep.PIDs {
			if !kp.Gone && !slices.Contains(out, kp.PID) {
				out = append(out, kp.PID)
			}
		}
	case !sweepOK:
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// describePID names a process for an error message: its pid, image name and, for a Chrome
// helper, its --type.
func describePID(pid int) string {
	d := strconv.Itoa(pid)
	p, err := proc.Info(pid)
	switch {
	case err != nil:
		return d + " (" + err.Error() + ")"
	case p.Zombie:
		return d + " (exited)"
	case p.Exe == "":
		return d + " (image unknown)"
	}
	d += " " + filepath.Base(p.Exe)
	for _, a := range p.Args {
		if t, ok := strings.CutPrefix(a, "--type="); ok {
			d += " --type=" + t
			break
		}
	}
	return d
}

// stop ends the main process and says how it ended. What it sees is kept in b.trace.
//
// After Browser.close the browser shuts down on its own: it closes its windows, closes its end
// of the debugging pipe, then writes out its profile and caches and exits. If the grace period
// runs out after it has closed the pipe, it is in that last stretch, and ending it then would
// interrupt those writes: on Windows a process ended while a write is in flight cannot finish
// terminating until the write completes, and keeps the profile's files open meanwhile. So a
// browser seen closing the pipe is given one more grace period before it is ended.
func (b *Browser) stop(ctx context.Context, o CloseOptions) proc.EndedBy {
	t0 := time.Now()
	tr := &b.trace
	tr.start = t0
	ended := func(as proc.EndedBy) {
		if tr.ended == 0 {
			tr.ended, tr.endedAs = time.Since(t0), as
		}
	}
	if !o.Force && !o.Kill {
		tr.requested = true
		grace := cmpDuration(o.GraceTimeout, DefaultCloseGrace)
		cctx, cancel := context.WithTimeout(ctx, grace)
		// The reply may never come: the browser can exit first.
		_, err := cdproto.Call(cctx, b.conn.Browser(), cdpbrowser.Close, cdproto.Empty{})
		tr.answered, tr.answerErr = time.Since(t0), err
		ok := b.waitShutdown(cctx)
		cancel()
		if !ok && tr.connEnded > 0 && browserHungUp(b.conn.Err()) && ctx.Err() == nil {
			tr.extended = grace
			ectx, cancel := context.WithTimeout(ctx, grace)
			ok = b.waitShutdown(ectx)
			cancel()
		}
		if ok {
			return proc.EndedByBrowser
		}
	}
	if !o.Kill && ctx.Err() == nil {
		if err := b.p.signalGroup(syscall.SIGTERM); errors.Is(err, errExited) {
			b.p.waitDone(cmpDuration(o.KillTimeout, DefaultKillGrace))
			return proc.EndedByBrowser
		}
		ended(proc.EndedBySIGTERM)
		tctx, cancel := context.WithTimeout(ctx, cmpDuration(o.TermTimeout, DefaultTermGrace))
		ok := b.waitDone(tctx)
		cancel()
		if ok {
			return proc.EndedBySIGTERM
		}
	}
	if err := b.p.signalGroup(syscall.SIGKILL); errors.Is(err, errExited) {
		b.p.waitDone(cmpDuration(o.KillTimeout, DefaultKillGrace))
		return proc.EndedByBrowser
	}
	ended(proc.EndedBySIGKILL)
	if b.p.waitReap(cmpDuration(o.KillTimeout, DefaultKillGrace)) {
		return proc.EndedBySIGKILL
	}
	return ""
}

// browserHungUp reports whether the connection ended because the browser closed its end of the
// pipe: reading reached end-of-file, or a write failed because the browser no longer reads (which
// of the two is seen first is a race when the browser closes both ends). Close does not close the
// connection itself before the browser has been ended, so a disconnection then is the browser's.
func browserHungUp(err error) bool {
	return errors.Is(err, io.EOF) || (errors.Is(err, cdp.ErrDisconnected) && action.CodeOf(err) == cdp.CodeDisconnected)
}

// waitShutdown waits for the main process to be reaped or ctx to end, noting in b.trace when the
// browser's end of the connection closed.
func (b *Browser) waitShutdown(ctx context.Context) bool {
	connDone := b.conn.Done()
	if b.trace.connEnded > 0 {
		connDone = nil
	}
	for {
		select {
		case <-b.p.done:
			return true
		case <-connDone:
			b.trace.connEnded = max(time.Since(b.trace.start), time.Nanosecond)
			connDone = nil
		case <-ctx.Done():
			return false
		}
	}
}

// waitDone waits for the main process to be reaped or ctx to end.
func (b *Browser) waitDone(ctx context.Context) bool {
	select {
	case <-b.p.done:
		return true
	case <-ctx.Done():
		return false
	}
}

// closeTrace is what the first Close saw while it ended the browser, times counted from its
// start, for the message of a close that could not be confirmed.
type closeTrace struct {
	start time.Time
	// requested says Browser.close was sent; answered is when its call returned and answerErr
	// why it failed (the browser may exit before it answers).
	requested bool
	answered  time.Duration
	answerErr error
	// connEnded is when the connection was seen to end (zero: not seen while waiting).
	connEnded time.Duration
	// extended is the extra grace given because the browser had closed its end of the pipe.
	extended time.Duration
	// ended is when the process group was first ended (zero: it was not), and endedAs the step
	// that ended it.
	ended   time.Duration
	endedAs proc.EndedBy
}

// String says in one line how the close went.
func (t closeTrace) String() string {
	if t.start.IsZero() {
		return ""
	}
	r := func(d time.Duration) string { return d.Round(time.Millisecond).String() }
	var parts []string
	switch {
	case !t.requested:
		parts = append(parts, "Browser.close not sent (forced close)")
	case t.answerErr != nil:
		parts = append(parts, "Browser.close not answered after "+r(t.answered)+" ("+t.answerErr.Error()+")")
	default:
		parts = append(parts, "Browser.close answered after "+r(t.answered))
	}
	if t.requested {
		if t.connEnded > 0 {
			parts = append(parts, "the connection ended after "+r(t.connEnded))
		} else {
			parts = append(parts, "the connection stayed open")
		}
	}
	if t.extended > 0 {
		parts = append(parts, "given "+r(t.extended)+" more to finish its shutdown")
	}
	if t.ended > 0 {
		parts = append(parts, "its processes were ended after "+r(t.ended))
	} else {
		parts = append(parts, "its processes were not ended before the main process exited")
	}
	return "close: " + strings.Join(parts, ", ")
}

// sweep ends processes left behind with this profile and clears its lock
// files. It reports whether nothing of the profile is confirmed left; a
// skipped sweep confirms nothing.
func (b *Browser) sweep(ctx context.Context, rep *CloseReport) bool {
	var roots []string
	for _, r := range b.sweepRoots {
		if insideAny(runtime.GOOS, b.udd, []string{r}) {
			roots = append(roots, r)
		}
	}
	if len(roots) == 0 {
		// Nothing proves that no helper of this profile is left, so the
		// browser is not reported as gone (and the profile is kept).
		rep.SweepSkipped = "the profile is not inside a managed directory"
		return false
	}
	r, err := proc.KillByUserDataDir(ctx, b.udd, proc.KillOptions{
		Roots: roots, ClearLocks: true, TermGrace: time.Second, KillGrace: 2 * time.Second,
	})
	if err != nil {
		rep.SweepSkipped = err.Error()
		b.log.Warn("leftover-process sweep failed", "dir", b.udd, "err", err)
		return action.CodeOf(err) == proc.CodeInexactListing && r.ConfirmedGone
	}
	rep.Sweep = &r
	return r.ConfirmedGone
}

// removeProfile deletes the profile directory. It is the only place a
// profile is removed, and it refuses anything but a plain directory (not a
// symlink) that lies strictly inside the ephemeral root or a managed root
// and is not, does not contain and is not inside a default browser directory
// or the home directory.
func (b *Browser) removeProfile() error {
	if !insideAny(runtime.GOOS, b.udd, b.sweepRoots) {
		return fmt.Errorf("refusing to remove %s: it is not inside a managed directory", b.udd)
	}
	if err := checkNotDefaultDir(b.udd); err != nil {
		return err
	}
	fi, err := os.Lstat(b.udd)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("refusing to remove %s: it is not a plain directory", b.udd)
	}
	return os.RemoveAll(b.udd)
}

// RemoveProfile removes the profile directory after Close, for a profile
// that was kept for a relaunch that will not happen (Close with
// KeepUserDataDir). It does nothing unless the browser removes its profile
// (RemovesUserDataDir) and Close confirmed every process gone, and it
// applies the same guards as Close. It reports whether the directory is
// gone.
func (b *Browser) RemoveProfile() (bool, error) {
	b.closeMu.Lock()
	defer b.closeMu.Unlock()
	if b.closeReport == nil || !b.closeReport.ConfirmedGone {
		return false, action.New(CodeCloseIncomplete, "the browser is not confirmed closed, so its profile is kept",
			"Close the browser first.")
	}
	if !b.removeUDD {
		return false, nil
	}
	if b.closeReport.RemovedUserDataDir {
		return true, nil
	}
	if err := b.removeProfile(); err != nil {
		return false, err
	}
	b.closeReport.RemovedUserDataDir = true
	return true, nil
}

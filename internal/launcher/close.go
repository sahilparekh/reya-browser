package launcher

import (
	"context"
	"errors"
	"fmt"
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
	// proc.EndedBySIGKILL. Empty if it could not be ended.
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
}

// Close ends the browser and cleans up after it: Browser.close (unless Force
// or Kill), then SIGTERM and SIGKILL to its process group while the main
// process is still unreaped, then a sweep of processes started with this
// user-data-dir (when it lies in a managed root), then removal of the profile
// directory if it is ephemeral and everything is confirmed gone.
//
// ctx bounds the polite steps; once it ends, Close goes straight to SIGKILL
// and still finishes the cleanup. Close may be called more than once; later
// calls return the first report. The error is non-nil only when the browser
// could not be confirmed gone.
func (b *Browser) Close(ctx context.Context, o CloseOptions) (CloseReport, error) {
	b.closeMu.Lock()
	defer b.closeMu.Unlock()
	if b.closeReport != nil {
		return *b.closeReport, b.closeErr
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
	_ = b.conn.Close()
	// On Windows, every process the browser started is in its job: end what is left and wait
	// for the job to empty (a no-op elsewhere). This runs before the main process's state is
	// read, since ending the job may be what lets it exit.
	leftover, groupErr := b.p.drainGroup()
	defer b.p.releaseGroup()
	exit, reaped := b.p.exitInfo()
	if reaped {
		rep.Exit = exit
		b.p.stopStderr()
	} else {
		rep.EndedBy = ""
	}

	// The sweep and the removal always run to the end, even when ctx has
	// ended: leaving them half done is worse than a late return.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	sweepOK := b.sweep(sctx, &rep)
	rep.ConfirmedGone = reaped && sweepOK && len(leftover) == 0 && groupErr == nil
	if rep.ConfirmedGone && b.removeUDD && !o.KeepUserDataDir {
		if err := b.removeProfile(); err != nil {
			b.log.Warn("could not remove the ephemeral profile", "dir", b.udd, "err", err)
		} else {
			rep.RemovedUserDataDir = true
		}
	}

	var err error
	if !rep.ConfirmedGone {
		msg := fmt.Sprintf("the browser (pid %d) could not be confirmed gone", b.p.pid)
		if runtime.GOOS == "windows" {
			msg += closeDetail(reaped, b.p.reapDiagnosis(), rep, leftover, groupErr)
		}
		err = action.New(CodeCloseIncomplete, msg,
			"Some browser processes may still run. Close the session again with force, or end the processes that use "+b.udd+".")
	}
	b.log.Info("browser closed", "pid", b.p.pid, "ended_by", rep.EndedBy, "exit", rep.Exit.String(),
		"confirmed_gone", rep.ConfirmedGone, "removed_profile", rep.RemovedUserDataDir)
	b.closeReport, b.closeErr = &rep, err
	return rep, err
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
			ds = append(ds, describePID(pid))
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
	// Signalled and Exited say the process has terminated: its handle is signalled, or its exit
	// code is set. A terminated process has freed its resources and closed its handles, but its
	// object, and its place in the job's list, lives on while anything (this process included)
	// holds a handle to it: it runs nothing and holds no file, so it counts as gone.
	Signalled, Exited bool
}

// stillRunning returns the pids of the processes that are not confirmed gone: each one opened,
// still the browser's and not terminated, or one that could not be looked at at all.
func stillRunning(ps []groupProcess) []int {
	var out []int
	for _, p := range ps {
		switch {
		case p.NotFound:
		case p.Opened && (p.Signalled || p.Exited || !p.InJob):
		default:
			if !slices.Contains(out, p.PID) {
				out = append(out, p.PID)
			}
		}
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
		return d + " (exited, not yet released)"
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

// stop ends the main process and says how it ended.
func (b *Browser) stop(ctx context.Context, o CloseOptions) proc.EndedBy {
	if !o.Force && !o.Kill {
		grace := cmpDuration(o.GraceTimeout, DefaultCloseGrace)
		cctx, cancel := context.WithTimeout(ctx, grace)
		// The reply may never come: the browser can exit first.
		_, _ = cdproto.Call(cctx, b.conn.Browser(), cdpbrowser.Close, cdproto.Empty{})
		if b.waitDone(cctx) {
			cancel()
			return proc.EndedByBrowser
		}
		cancel()
	}
	if !o.Kill && ctx.Err() == nil {
		if err := b.p.signalGroup(syscall.SIGTERM); errors.Is(err, errExited) {
			b.p.waitDone(cmpDuration(o.KillTimeout, DefaultKillGrace))
			return proc.EndedByBrowser
		}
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
	if b.p.waitDone(cmpDuration(o.KillTimeout, DefaultKillGrace)) {
		return proc.EndedBySIGKILL
	}
	return ""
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

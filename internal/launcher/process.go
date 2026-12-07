package launcher

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// errExited means the main process has exited, so its group is no longer
// signalled.
var errExited = errors.New("browser process already exited")

// process is the browser's main process and its pipes.
type process struct {
	cmd *exec.Cmd
	pid int

	toBrowser   *os.File // parent end of the pipe that is the browser's fd 3
	fromBrowser *os.File // parent end of the pipe that is the browser's fd 4

	stderr     *tailBuffer
	stderrR    *os.File
	stderrDone chan struct{}

	requested atomic.Bool // Close was called; copied into Exit

	sys procSys // per-OS state (the Windows job object)

	// testGroup, when set (tests), replaces the per-OS look at the browser's process group in
	// drain: it says what each process of the group is doing, as the Windows job's would.
	testGroup func() ([]groupProcess, error)
	// testDrains counts the calls of drain that used testGroup, so a test can tell the looks of
	// one drain from those of the next.
	testDrains atomic.Int32

	startTook time.Duration // how long starting the process took
	setupTook time.Duration // how long afterStart took

	mu     sync.Mutex
	exited bool // the main process has exited; it may not be reaped yet
	exit   Exit
	done   chan struct{} // closed after the main process is reaped
}

// startProcess starts path with args and env. The browser reads commands
// from its fd 3 and writes replies and events to its fd 4 (on Windows, from
// the inherited handles named by --remote-debugging-io-pipes); its stdout and
// stderr go to one pipe whose tail is kept.
func startProcess(path string, args, env []string) (_ *process, err error) {
	var files []*os.File
	closeAll := func() {
		for _, f := range files {
			_ = f.Close()
		}
	}
	defer func() {
		if err != nil {
			closeAll()
		}
	}()
	pipe := func() (r, w *os.File, err error) {
		r, w, err = os.Pipe()
		if err == nil {
			files = append(files, r, w)
		}
		return r, w, err
	}
	childIn, toBrowser, err := pipe()
	if err != nil {
		return nil, err
	}
	fromBrowser, childOut, err := pipe()
	if err != nil {
		return nil, err
	}
	stderrR, stderrW, err := pipe()
	if err != nil {
		return nil, err
	}
	// Our ends are never handed to a child process: not to this browser, and not
	// to one started later or meanwhile (another session's browser).
	if err := noInherit(toBrowser, fromBrowser, stderrR); err != nil {
		return nil, err
	}

	cmd := exec.Command(path, args...)
	cmd.Env = env
	// *os.File values are handed to the child directly, so Wait never
	// waits for helper processes that inherited the descriptors.
	cmd.Stdout = stderrW
	cmd.Stderr = stderrW
	if err := attachPipes(cmd, childIn, childOut); err != nil {
		return nil, err
	}

	p := &process{
		cmd: cmd, toBrowser: toBrowser, fromBrowser: fromBrowser,
		stderr: newTailBuffer(StderrTailBytes), stderrR: stderrR, stderrDone: make(chan struct{}),
		done: make(chan struct{}),
	}
	started := make(chan error, 1)
	go p.run(started)
	if err := <-started; err != nil {
		return nil, err
	}
	// The child has its copies; ours would keep the pipes open after it
	// exits and hide the end-of-file.
	_ = childIn.Close()
	_ = childOut.Close()
	_ = stderrW.Close()
	go func() {
		defer close(p.stderrDone)
		_, _ = io.Copy(p.stderr, stderrR)
	}()
	return p, nil
}

// run starts the process and waits for it on the same goroutine. On Linux the
// goroutine stays locked to its OS thread for the life of the browser,
// because the parent-death signal fires when the creating thread exits, not
// the process.
func (p *process) run(started chan<- error) {
	if lockThreadForChild {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	t0 := time.Now()
	if err := p.cmd.Start(); err != nil {
		started <- err
		return
	}
	p.startTook = time.Since(t0)
	p.pid = p.cmd.Process.Pid
	err := p.afterStart()
	p.setupTook = time.Since(t0) - p.startTook
	if err != nil {
		// The browser could not be contained (on Windows it is still suspended): end it.
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
		p.mu.Lock()
		p.exited = true
		p.afterReap()
		p.mu.Unlock()
		p.releaseGroup()
		started <- err
		return
	}
	started <- nil

	// Learn of the exit without reaping, so the process group id stays
	// reserved while signalGroup checks p.exited.
	// Where that is not supported (waitExited fails), the group stays
	// signallable until the reap below; the window between the reap and
	// setting exited cannot be closed there.
	if waitExited(p.pid) == nil {
		p.mu.Lock()
		p.exited = true
		p.mu.Unlock()
	}

	_ = p.cmd.Wait()
	p.mu.Lock()
	p.exited = true
	p.mu.Unlock()
	e := Exit{Code: -1, Requested: p.requested.Load(), At: time.Now()}
	if st := p.cmd.ProcessState; st != nil {
		e.Code = st.ExitCode()
		if sig, ok := exitSignal(st); ok {
			e.Code = -1
			e.Signal = sig
		}
	}
	p.mu.Lock()
	p.exit = e
	p.afterReap()
	p.mu.Unlock()
	close(p.done)
}

// signalGroup sends sig to the browser's process group, but only while the
// main process has not been reaped: until then its pid, which is also the
// group id, cannot belong to anything else.
func (p *process) signalGroup(sig syscall.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exited {
		return errExited
	}
	return p.killGroup(sig)
}

func (p *process) exitInfo() (Exit, bool) {
	select {
	case <-p.done:
	default:
		return Exit{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exit, true
}

// waitDone waits up to d for the process to be reaped.
func (p *process) waitDone(d time.Duration) bool {
	if d <= 0 {
		select {
		case <-p.done:
			return true
		default:
			return false
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.done:
		return true
	case <-t.C:
		return false
	}
}

// drain ends what is left of the browser's process group and waits, up to budget, for every
// process of it to be gone (see drainGroup and waitGroup). running are the processes that may
// still run; finishing those that have stopped and are only finishing their termination.
func (p *process) drain(budget time.Duration) (running, finishing []int, err error) {
	if p.testGroup != nil {
		p.testDrains.Add(1)
		return waitGroup(p.testGroup, time.Now().Add(budget))
	}
	return p.drainGroup(budget)
}

// waitReap waits up to d for the main process to be reaped, but no longer than finishingGrace
// once it is seen to have stopped and to be only finishing its termination (mainExiting): its
// reap may then be long in coming, and drain looks at it with the rest of the group.
func (p *process) waitReap(d time.Duration) bool {
	deadline := time.Now().Add(d)
	var stopped time.Time
	for {
		if p.waitDone(min(groupPoll, time.Until(deadline))) {
			return true
		}
		now := time.Now()
		if !now.Before(deadline) {
			return false
		}
		if p.mainExiting() {
			if stopped.IsZero() {
				stopped = now
			} else if now.Sub(stopped) >= finishingGrace {
				return false
			}
		}
	}
}

// waitStderr waits up to d for the output pipe to reach end-of-file (helper
// processes may still hold it open).
func (p *process) waitStderr(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.stderrDone:
	case <-t.C:
	}
}

// stopStderr stops reading the output pipe.
func (p *process) stopStderr() {
	p.waitStderr(200 * time.Millisecond)
	_ = p.stderrR.Close()
	<-p.stderrDone
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newTailBuffer(max int) *tailBuffer { return &tailBuffer{max: max} }

func (t *tailBuffer) Write(b []byte) (int, error) {
	n := len(b)
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(b) >= t.max {
		t.buf = append(t.buf[:0], b[len(b)-t.max:]...)
		return n, nil
	}
	if over := len(t.buf) + len(b) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, b...)
	return n, nil
}

func (t *tailBuffer) bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return bytes.Clone(t.buf)
}

// lastLine returns the last non-empty line, at most 300 bytes.
func (t *tailBuffer) lastLine() string {
	b := bytes.TrimRight(t.bytes(), "\r\n\t ")
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	b = bytes.TrimSpace(b)
	if len(b) > 300 {
		b = append(b[:300:300], "…"...)
	}
	return string(b)
}

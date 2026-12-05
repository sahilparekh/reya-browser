//go:build unix

package display

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"golang.org/x/sys/unix"
)

// scriptXvfb writes a shell script that stands in for Xvfb and returns its path. The script gets
// the -displayfd pipe as fd 3, like the real server.
func scriptXvfb(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "Xvfb")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// pidFileOf reads the pid a script wrote to path, waiting for it a little.
func pidFileOf(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return n
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the script wrote no pid to %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// openFDs counts this process's open file descriptors below 4096.
func openFDs(t *testing.T) int {
	t.Helper()
	n := 0
	for fd := range 4096 {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil {
			n++
		}
	}
	return n
}

// Options.Dir is documented as created with mode 0700, and the service passes <run>/display,
// which nothing else creates. The first virtual display on a fresh machine must still start.
func TestReviewDisplayDirIsCreated(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	run := t.TempDir() // the run directory exists; its display folder does not
	dir := Dir(run)
	o := r.m.o
	o.Dir = dir
	m, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	l, err := m.Acquire(context.Background(), Request{Session: "s1", Screen: Size{1920, 1080}})
	if err != nil {
		t.Fatalf("the first virtual display under a fresh run directory: %v", err)
	}
	defer l.Release()
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("display directory: %v %v", fi, err)
	}
}

// A session whose persona screen is outside the limits (a phone, 390x844) gets the default
// display size; the lease must still say that the display differs from the screen asked for, so
// the session is told.
func TestReviewMismatchForOutOfRangeScreen(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	l := r.acquire(t, "phone", Size{390, 844})
	defer l.Release()
	if l.Size() == (Size{390, 844}) {
		t.Skip("the display took the phone's size")
	}
	if !l.Mismatch() {
		t.Errorf("display %v for a %v screen, but Mismatch is false", l.Size(), Size{390, 844})
	}
}

// After Close stops a display that is still leased, the lease must not report that its display
// works: a supervisor asking Err after its browser died would restart the browser on a display
// that is gone.
func TestReviewLeaseErrAfterClose(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	l := r.acquire(t, "s1", Size{1920, 1080})
	r.m.Close()
	waitGone(t, l.PID())
	if err := l.Err(); err == nil {
		t.Error("Err is nil for a display that Close stopped")
	}
	l.Release()
}

// A server that reports its number and then exits before accepting a connection is a start
// failure: one daemon-wide display.failed with DISPLAY_START_FAILED, not a second one claiming
// DISPLAY_LOST for a display nobody ever used.
func TestReviewExitAfterNumberReportedOnce(t *testing.T) {
	exe := scriptXvfb(t, "echo 5 >&3\nexit 1")
	r := newRig(t, fakeOK, func(o *Options) { o.Xvfb = exe; o.StartTimeout = 3 * time.Second })
	_, err := r.m.Acquire(context.Background(), Request{Session: "s1", Screen: Size{1920, 1080}})
	if action.CodeOf(err) != CodeStartFailed {
		t.Fatalf("err = %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	var codes []string
	for _, e := range r.events(t) {
		if e.Type == EventFailed && e.Session == "" {
			var d map[string]any
			_ = json.Unmarshal(e.Data, &d)
			codes = append(codes, d["code"].(string))
		}
	}
	if len(codes) != 1 || codes[0] != string(CodeStartFailed) {
		t.Errorf("daemon-wide display.failed codes %v, want one %s", codes, CodeStartFailed)
	}
}

// A server that writes something other than a number on the display pipe, but keeps running,
// is not described as having exited, and the failure is reported without an extra wait.
func TestReviewGarbageDisplayNumberMessage(t *testing.T) {
	exe := scriptXvfb(t, "echo 'not a number' >&3\nexec 3>&-\nexec sleep 30")
	r := newRig(t, fakeOK, func(o *Options) { o.Xvfb = exe; o.StartTimeout = 5 * time.Second })
	start := time.Now()
	_, err := r.m.Acquire(context.Background(), Request{Session: "s1", Screen: Size{1920, 1080}})
	took := time.Since(start)
	if action.CodeOf(err) != CodeStartFailed {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "exited before it was ready") {
		t.Errorf("a running server is said to have exited: %v", err)
	}
	if took > 1500*time.Millisecond {
		t.Errorf("the failure took %s", took)
	}
}

// What a helper writes on the display pipe, and what it does afterwards: every case fails with
// DISPLAY_START_FAILED within the start timeout (plus the reader's grace), and leaves no process,
// directory or file descriptor behind.
func TestReviewHostileDisplayFD(t *testing.T) {
	cases := []struct {
		name, body string
	}{
		{"garbage", "echo 'garbage' >&3\nexec 3>&-\nexec sleep 30"},
		{"negative", "echo -- -1 >&3\nexec 3>&-\nexec sleep 30"},
		{"huge text", "head -c 100000 /dev/zero | tr '\\0' '7' >&3\nexec 3>&-\nexec sleep 30"},
		{"huge number", "echo 4294967296 >&3\nexec 3>&-\nexec sleep 30"},
		{"partial, kept open", "printf 12 >&3\nexec sleep 30"},
		{"partial, closed, no listener", "printf 12 >&3\nexec 3>&-\nexec sleep 30"},
		{"nothing, closed", "exec 3>&-\nexec sleep 30"},
		{"exits at once", "exit 3"},
		{"number, never accepts", "echo 9 >&3\nexec 3>&-\nexec sleep 30"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			exe := scriptXvfb(t, "echo $$ > "+pidFile+"\n"+c.body)
			const timeout = 1500 * time.Millisecond
			r := newRig(t, fakeOK, func(o *Options) { o.Xvfb = exe; o.StartTimeout = timeout })
			before := openFDs(t)
			start := time.Now()
			l, err := r.m.Acquire(context.Background(), Request{Session: "s1", Screen: Size{1920, 1080}})
			took := time.Since(start)
			if l != nil || action.CodeOf(err) != CodeStartFailed {
				t.Fatalf("got %v %v", l, err)
			}
			// The timeout, an X set-up that may run a second over it, and the reader's grace.
			if took > timeout+3500*time.Millisecond {
				t.Errorf("the failure took %s", took)
			}
			pid := pidFileOf(t, pidFile)
			waitGone(t, pid)
			if ds := instanceDirs(t, r.dir); len(ds) != 0 {
				t.Errorf("directories left: %v", ds)
			}
			time.Sleep(100 * time.Millisecond)
			if after := openFDs(t); after > before {
				t.Errorf("%d file descriptors before, %d after", before, after)
			}
		})
	}
}

// Cancelling the caller's context during the start ends it promptly, with the helper gone and
// nothing left.
func TestReviewCancelDuringStart(t *testing.T) {
	r := newRig(t, fakeNeverReady, func(o *Options) { o.StartTimeout = 20 * time.Second })
	before := openFDs(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	l, err := r.m.Acquire(ctx, Request{Session: "s1", Screen: Size{1920, 1080}})
	if l != nil || err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v %v", l, err)
	}
	if took := time.Since(start); took > 7*time.Second {
		t.Errorf("cancel took %s", took)
	}
	if ds := instanceDirs(t, r.dir); len(ds) != 0 {
		t.Errorf("directories left: %v", ds)
	}
	locks, _ := filepath.Glob(filepath.Join(r.lockDir, ".X*-lock"))
	if len(locks) != 0 {
		t.Errorf("lock files left: %v", locks)
	}
	time.Sleep(100 * time.Millisecond)
	if after := openFDs(t); after > before {
		t.Errorf("%d file descriptors before, %d after", before, after)
	}
	// A later start is not affected.
	r2 := newRig(t, fakeOK, nil)
	l2 := r2.acquire(t, "s2", Size{1920, 1080})
	l2.Release()
}

// Sessions of several sizes acquiring and releasing at once (run with -race): one display per
// size, each lease on a live display of its size, every display stopped at the end.
func TestReviewConcurrentSizes(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	sizes := []Size{{1920, 1080}, {1366, 768}, {1440, 900}}
	var wg sync.WaitGroup
	var mu sync.Mutex
	pids := map[Size]map[int]bool{}
	var leases []*Lease
	for i := range 9 {
		wg.Go(func() {
			sz := sizes[i%len(sizes)]
			l, err := r.m.Acquire(context.Background(), Request{Session: "s" + strconv.Itoa(i), Screen: sz})
			if err != nil {
				t.Error(err)
				return
			}
			if l.Size() != sz || l.Err() != nil {
				t.Errorf("lease %v for %v: %v", l.Size(), sz, l.Err())
			}
			mu.Lock()
			if pids[sz] == nil {
				pids[sz] = map[int]bool{}
			}
			pids[sz][l.PID()] = true
			leases = append(leases, l)
			mu.Unlock()
		})
	}
	wg.Wait()
	for sz, ps := range pids {
		if len(ps) != 1 {
			t.Errorf("%v: %d displays", sz, len(ps))
		}
	}
	for _, l := range leases {
		wg.Go(func() { l.Release(); l.Release() })
	}
	wg.Wait()
	for _, l := range leases {
		waitGone(t, l.PID())
	}
	if n := countType(r.events(t), EventStopped, ""); n != len(sizes) {
		t.Errorf("%d stopped events, want %d", n, len(sizes))
	}
	if ds := instanceDirs(t, r.dir); len(ds) != 0 {
		t.Errorf("directories left: %v", ds)
	}
}

// A lease taken while the last one is being released never ends up on a stopping display.
func TestReviewAcquireWhileStopping(t *testing.T) {
	r := newRig(t, fakeIgnoreTerm, nil) // a slow stop: SIGTERM is ignored, so the grace runs out
	for i := range 3 {
		a := r.acquire(t, "a", Size{1920, 1080})
		var b *Lease
		var wg sync.WaitGroup
		wg.Go(a.Release)
		wg.Go(func() { b = r.acquire(t, "b", Size{1920, 1080}) })
		wg.Wait()
		if b == nil {
			return
		}
		// Either b took a's display over (its acquire won the race), or the release stopped it:
		// Release returns once the server is reaped, so it is gone already.
		if b.PID() != a.PID() && alive(a.PID()) {
			t.Fatalf("round %d: a's display (%d) still runs after its last Release returned", i, a.PID())
		}
		if !alive(b.PID()) || b.Err() != nil {
			t.Fatalf("round %d: the lease is on a stopped display (%d): %v", i, b.PID(), b.Err())
		}
		b.Release()
		if alive(b.PID()) {
			t.Fatalf("round %d: b's display (%d) still runs after its last Release returned", i, b.PID())
		}
	}
}

// Both orders of the race above, made deterministic: an acquire before the last release takes
// the display over and keeps it running; one after it gets a new display, and the old one is
// gone when Release returns.
func TestReviewAcquireReleaseOrders(t *testing.T) {
	r := newRig(t, fakeIgnoreTerm, nil)
	a := r.acquire(t, "a", Size{1920, 1080})
	b := r.acquire(t, "b", Size{1920, 1080}) // before a's release: the same display
	a.Release()
	if b.PID() != a.PID() || !alive(b.PID()) || b.Err() != nil {
		t.Fatalf("taken over: a %d, b %d alive %v: %v", a.PID(), b.PID(), alive(b.PID()), b.Err())
	}
	b.Release()
	if alive(b.PID()) {
		t.Fatalf("pid %d runs after the last Release returned", b.PID())
	}
	c := r.acquire(t, "c", Size{1920, 1080}) // after it: a new display
	defer c.Release()
	if c.PID() == b.PID() || !alive(c.PID()) {
		t.Fatalf("after the release: b %d, c %d alive %v", b.PID(), c.PID(), alive(c.PID()))
	}
}

// Close returns once every server it stopped has been reaped, including ones that ignore
// SIGTERM.
func TestReviewCloseWaitsForServers(t *testing.T) {
	r := newRig(t, fakeIgnoreTerm, nil)
	a := r.acquire(t, "a", Size{1920, 1080})
	b := r.acquire(t, "b", Size{1366, 768})
	r.m.Close()
	for _, l := range []*Lease{a, b} {
		if alive(l.PID()) {
			t.Errorf("pid %d runs after Close returned", l.PID())
		}
		l.Release()
	}
}

// The cookie never shows in events, statuses, records, the lease's environment or arguments, or
// error messages of a refused set-up.
func TestReviewCookieNotExposed(t *testing.T) {
	r := newRig(t, fakeOK, nil)
	l := r.acquire(t, "s1", Size{1920, 1080})
	cookie := l.in.cookie
	forms := []string{string(cookie), hex.EncodeToString(cookie), strings.ToUpper(hex.EncodeToString(cookie)),
		base64.StdEncoding.EncodeToString(cookie), base64.RawStdEncoding.EncodeToString(cookie)}
	var texts []string
	for _, e := range r.events(t) {
		texts = append(texts, string(e.Data))
	}
	st, _ := json.Marshal(r.m.Status())
	rs, _ := ReadStatus(r.dir)
	rsj, _ := json.Marshal(rs)
	rec, _ := os.ReadFile(filepath.Join(l.in.dir, recordFile))
	texts = append(texts, string(st), string(rsj), string(rec), strings.Join(l.Env(), " "), strings.Join(l.Args(), " "),
		strings.Join(l.in.cmd.Args, " "))
	for _, txt := range texts {
		for _, f := range forms {
			if strings.Contains(txt, f) {
				t.Errorf("the cookie shows in %q", txt)
			}
		}
	}
	l.Release()
}

// The Xauthority file is written by rename: a symbolic link planted at its path is replaced, not
// followed, and the file it pointed to is untouched.
func TestReviewXauthorityReplacesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "Xauthority")
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
	if err := writeXauthority(p, cookieEntries(testCookie, "1")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Errorf("the link target was written: %q", b)
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o600 {
		t.Errorf("Xauthority %v %v", fi.Mode(), err)
	}
}

// ParseXauthority on truncated or hostile input returns an error, never panics, and a hostname
// entry round-trips with big-endian lengths.
func TestReviewParseXauthorityHostile(t *testing.T) {
	good, _ := EncodeXauthority(cookieEntries(testCookie, "12"))
	first, _ := EncodeXauthority(cookieEntries(testCookie, "12")[:1])
	for i := range good {
		if _, err := ParseXauthority(good[:i]); i > 0 && i != len(first) && err == nil {
			t.Errorf("truncated at %d parsed", i)
		}
	}
	// A length that claims more than there is.
	bad := []byte{0xff, 0xff, 0xff, 0xff}
	if _, err := ParseXauthority(bad); err == nil {
		t.Error("an overlong field parsed")
	}
	es, err := ParseXauthority(good)
	if err != nil || es[0].Number != "12" || es[len(es)-1].Family != FamilyWild {
		t.Errorf("%+v %v", es, err)
	}
	// The wildcard entry: family ffff, empty address and number, then the name and data lengths.
	wild, _ := EncodeXauthority([]XauthEntry{{Family: FamilyWild, Name: CookieName, Data: testCookie}})
	want := append([]byte{0xff, 0xff, 0, 0, 0, 0, 0, 18}, CookieName...)
	want = append(append(want, 0, 16), testCookie...)
	if string(wild) != string(want) {
		t.Errorf("wildcard entry % x", wild)
	}
}

// xSetup against hostile servers: truncated replies, a failure whose reason never arrives,
// further-authentication, garbage, silence. It returns an error within its timeout, never panics
// and never reports success.
func TestReviewXSetupHostileReplies(t *testing.T) {
	failHead := func(reasonLen int) []byte {
		h := []byte{0, byte(reasonLen), 11, 0, 0, 0}
		return binary.LittleEndian.AppendUint16(h, 0xffff)
	}
	cases := []struct {
		name  string
		reply []byte
		hold  bool // keep the connection open after the reply
	}{
		{"nothing, closed", nil, false},
		{"silence", nil, true},
		{"three bytes", []byte{1, 0, 11}, false},
		{"three bytes, held", []byte{1, 0, 11}, true},
		{"failed, reason missing", failHead(255), true},
		{"authenticate", []byte{2, 0, 0, 0, 0, 0, 0xff, 0xff}, false},
		{"garbage", []byte{0x7f, 1, 2, 3, 4, 5, 6, 7}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			go func() {
				buf := make([]byte, 64)
				_, _ = b.Read(buf)
				_, _ = b.Write(c.reply)
				if c.hold {
					time.Sleep(3 * time.Second)
				}
				b.Close()
			}()
			start := time.Now()
			err := xSetup(a, testCookie, 300*time.Millisecond)
			if err == nil {
				t.Error("success reported")
			}
			if took := time.Since(start); took > 1500*time.Millisecond {
				t.Errorf("took %s", took)
			}
		})
	}
}

// Displays that cannot be parsed or reached are refused quickly; a TCP display that does not
// answer costs at most the probe timeout; abstract sockets are tried only on Linux.
func TestReviewDetectForms(t *testing.T) {
	x11 := shortDir(t)
	for _, d := range []string{":", ":.0", "::0", ":99999999999999999999", ":1e3", "host:", ":0 ", "\x00:0"} {
		n := detect(probeEnv{goos: "linux", getenv: envOf(map[string]string{"DISPLAY": d}), x11Dir: x11, timeout: 200 * time.Millisecond})
		if n.Found() {
			t.Errorf("DISPLAY=%q found %+v", d, n)
		}
	}
	// A TCP port nobody listens on: refused at once.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	if port > 6000 {
		start := time.Now()
		n := detect(probeEnv{goos: "linux", getenv: envOf(map[string]string{"DISPLAY": "127.0.0.1:" + strconv.Itoa(port-6000)}),
			x11Dir: x11, timeout: 200 * time.Millisecond})
		if n.Found() || time.Since(start) > time.Second {
			t.Errorf("closed TCP display: %+v after %s", n, time.Since(start))
		}
	}
	// On macOS the abstract name is never tried even if DISPLAY says :N.
	if n := detect(probeEnv{goos: "freebsd", getenv: envOf(map[string]string{"DISPLAY": ":3"}), x11Dir: DefaultX11Dir, timeout: 100 * time.Millisecond}); n.Found() && strings.HasPrefix(n.Socket, "@") {
		t.Errorf("an abstract socket off Linux: %+v", n)
	}
}

// Stale records under the display directory: a symbolic link named like an instance directory
// is neither followed nor removed, and records with hostile pids (0, -1, 1, this process) or
// numbers never cause a signal or the removal of a lock file that names a live process.
func TestReviewReapHostileRecords(t *testing.T) {
	dir, sock := filepath.Join(t.TempDir(), "display"), shortDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRecordFile(t, outside, &record{Display: ":1", Number: 1, PID: 999999, OwnerPID: 999999})
	if err := os.Symlink(outside, filepath.Join(dir, "x-link")); err != nil {
		t.Fatal(err)
	}
	me := os.Getpid()
	for i, pid := range []int{0, -1, 1, me, -me} {
		sub, err := os.MkdirTemp(dir, "x-")
		if err != nil {
			t.Fatal(err)
		}
		num := 40 + i
		writeRecordFile(t, sub, &record{Display: ":" + strconv.Itoa(num), Number: num, PID: pid, ProcStart: 1, Exe: "/bin/sh",
			Auth: "/etc/passwd", OwnerPID: 999999})
		// A lock file naming a live process (this one).
		if err := os.WriteFile(lockFile(sock, num), []byte(strconv.Itoa(me)), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	// A record whose number is negative and whose pid is gone.
	sub, _ := os.MkdirTemp(dir, "x-")
	writeRecordFile(t, sub, &record{Display: ":-1", Number: -1, PID: 999999, OwnerPID: 999999})
	n, err := reap(dir, sock, sock, 100*time.Millisecond, discardLog())
	if err != nil || n != 0 {
		t.Errorf("reap = %d %v", n, err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Error("a file behind a linked directory was removed")
	}
	if _, err := os.Lstat(filepath.Join(dir, "x-link")); err != nil {
		t.Error("the link itself is gone (harmless) or was followed")
	}
	for i := range 5 {
		if _, err := os.Lstat(lockFile(sock, 40+i)); err != nil {
			t.Errorf("lock file %d naming a live process was removed", 40+i)
		}
	}
}

func discardLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// A shared display that is slow to start for one screen size must not hold up sessions of
// another size, and a caller waiting behind it must be able to give up. Starts of shared
// displays are serialized by one mutex held for the whole start (up to the start timeout), and
// the wait for it ignores the caller's context.
func TestReviewSlowStartBlocksOtherSizes(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The 1366x768 display takes three seconds to come up; others start at once.
	exe := scriptXvfb(t, "case \"$*\" in *1366x768*) sleep 3;; esac\nexec '"+self+"' \"$@\"")
	r := newRig(t, fakeOK, func(o *Options) { o.Xvfb = exe })
	slow := make(chan *Lease, 1)
	go func() {
		l, _ := r.m.Acquire(context.Background(), Request{Session: "slow", Screen: Size{1366, 768}})
		slow <- l
	}()
	time.Sleep(300 * time.Millisecond) // the slow start holds the start lock now
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	l, err := r.m.Acquire(ctx, Request{Session: "fast", Screen: Size{1920, 1080}})
	took := time.Since(start)
	if l != nil {
		l.Release()
	}
	if took > 1500*time.Millisecond {
		t.Errorf("a 1920x1080 display waited %s behind a slow 1366x768 start (its context allowed 1s): %v", took, err)
	}
	if s := <-slow; s != nil {
		s.Release()
	}
}

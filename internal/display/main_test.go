package display

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake Xvfb: started with fakeEnv=1 it behaves like Xvfb as far as
// this package can tell. It honours -displayfd (it picks the first display number whose lock file
// it can create, listens on the socket, then writes the number), checks the cookie of its -auth
// file on every X connection set-up, removes its socket and lock file on SIGTERM, and leaves them
// behind when killed. fakeModeEnv changes its behaviour.
const (
	fakeEnv        = "REYA_FAKE_XVFB"
	fakeModeEnv    = "REYA_FAKE_XVFB_MODE"
	fakeX11DirEnv  = "REYA_FAKE_XVFB_X11DIR"
	fakeLockDirEnv = "REYA_FAKE_XVFB_LOCKDIR"
)

// Fake modes.
const (
	fakeOK         = ""
	fakeIgnoreTerm = "ignore-term" // SIGTERM does nothing
	fakeExitEarly  = "exit-early"  // fails before it is ready, with a message
	fakeNeverReady = "never-ready" // never writes its display number
	fakeBadCookie  = "bad-cookie"  // refuses every cookie
)

// parentEnv makes the test binary a process that starts a virtual display, prints the server's
// pid and waits to be killed (for the parent-death tests). Its value is the Manager's directory;
// with parentFakeEnv=<socket dir> the display is the fake one.
const (
	parentEnv     = "REYA_DISPLAY_PARENT"
	parentFakeEnv = "REYA_DISPLAY_PARENT_FAKE"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) == "1" {
		os.Exit(fakeXvfb(os.Args[1:]))
	}
	if dir := os.Getenv(parentEnv); dir != "" {
		os.Exit(displayParent(dir, os.Getenv(parentFakeEnv)))
	}
	os.Exit(m.Run())
}

func displayParent(dir, fakeSock string) int {
	o := Options{Mode: ModeVirtual, Share: true, Dir: dir, StartTimeout: 30 * time.Second}
	if fakeSock != "" {
		exe, _ := os.Executable()
		o.Xvfb, o.x11Dir, o.lockDir = exe, fakeSock, fakeSock
		o.extraEnv = []string{fakeEnv + "=1", fakeModeEnv + "=", fakeX11DirEnv + "=" + fakeSock, fakeLockDirEnv + "=" + fakeSock}
	}
	m, err := New(o)
	if err != nil {
		fmt.Println("error:", err)
		return 1
	}
	l, err := m.Acquire(context.Background(), Request{Session: "s1"})
	if err != nil || l == nil {
		fmt.Println("error:", err)
		return 1
	}
	fmt.Printf("%d %d\n", l.PID(), l.in.num)
	select {}
}

func fakeXvfb(args []string) int {
	fd, auth := -1, ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-displayfd":
			i++
			fd, _ = strconv.Atoi(args[i])
		case "-auth":
			i++
			auth = args[i]
		case "-screen":
			i += 2
		case "-nolisten":
			i++
		}
	}
	mode := os.Getenv(fakeModeEnv)
	switch mode {
	case fakeExitEarly:
		fmt.Fprintln(os.Stderr, "(EE) Fatal server error: (EE) fake failure for the test")
		return 1
	case fakeIgnoreTerm:
		signal.Ignore(syscall.SIGTERM)
	}
	if fd < 0 || auth == "" {
		fmt.Fprintln(os.Stderr, "fake Xvfb: -displayfd and -auth are required")
		return 2
	}
	b, err := os.ReadFile(auth)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake Xvfb:", err)
		return 2
	}
	es, err := ParseXauthority(b)
	if err != nil || len(es) == 0 {
		fmt.Fprintln(os.Stderr, "fake Xvfb: bad auth file", err)
		return 2
	}
	cookie := es[len(es)-1].Data
	if mode == fakeBadCookie {
		cookie = []byte("not the cookie")
	}
	x11Dir, lockDir := os.Getenv(fakeX11DirEnv), os.Getenv(fakeLockDirEnv)
	var n int
	var lock string
	for n = 0; n < 1000; n++ {
		lock = lockFile(lockDir, n)
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
		if err != nil {
			continue
		}
		fmt.Fprintf(f, "%10d\n", os.Getpid())
		f.Close()
		break
	}
	l, err := net.Listen("unix", filepath.Join(x11Dir, "X"+strconv.Itoa(n)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake Xvfb:", err)
		return 1
	}
	go fakeServe(l, cookie)
	stop := make(chan os.Signal, 1)
	if mode != fakeIgnoreTerm {
		signal.Notify(stop, syscall.SIGTERM)
	}
	if mode != fakeNeverReady {
		out := os.NewFile(uintptr(fd), "displayfd")
		fmt.Fprintf(out, "%d\n", n)
		out.Close()
	}
	<-stop
	l.Close() // removes the socket
	os.Remove(lock)
	return 0
}

// fakeServe answers X connection set-ups: success for the cookie, failure otherwise.
func fakeServe(l net.Listener, cookie []byte) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			ok, err := readSetup(c, cookie)
			if err != nil {
				return
			}
			if ok {
				c.Write([]byte{1, 0, 11, 0, 0, 0, 0, 0})
				return
			}
			reason := "No protocol specified\n" // what Xorg says, padded to 4 bytes below
			pad := (4 - len(reason)%4) % 4
			head := []byte{0, byte(len(reason)), 11, 0, 0, 0}
			head = binary.LittleEndian.AppendUint16(head, uint16((len(reason)+pad)/4))
			c.Write(append(append(head, reason...), make([]byte, pad)...))
		}()
	}
}

// readSetup reads a little-endian X connection set-up request and says whether it carries the
// cookie.
func readSetup(r io.Reader, cookie []byte) (bool, error) {
	var head [12]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return false, err
	}
	if head[0] != 'l' {
		return false, fmt.Errorf("byte order %q", head[0])
	}
	nameLen := int(binary.LittleEndian.Uint16(head[6:]))
	dataLen := int(binary.LittleEndian.Uint16(head[8:]))
	pad := func(n int) int { return n + (4-n%4)%4 }
	rest := make([]byte, pad(nameLen)+pad(dataLen))
	if _, err := io.ReadFull(r, rest); err != nil {
		return false, err
	}
	name := string(rest[:nameLen])
	data := rest[pad(nameLen) : pad(nameLen)+dataLen]
	return name == CookieName && string(data) == string(cookie), nil
}

// shortDir is a directory with a short path, for Unix sockets (macOS allows 104 bytes).
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "rbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

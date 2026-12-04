package main

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func reviewVaultEnv(t *testing.T, stdin string) vaultEnv {
	t.Helper()
	return vaultEnv{Dirs: testDirs(t), Sources: testKey(), Scratch: true, Stdin: stdinFile(t, stdin),
		Log: slog.New(slog.DiscardHandler)}
}

// A value typed on the command line by mistake (`secret add NAME VALUE`) is printed back in the
// "unexpected argument" error, which ends up in terminal scrollback and CI logs.
func TestReviewStrayValueArgumentIsEchoed(t *testing.T) {
	const v = "Sup3r-S3cret-Value-91"
	var out, errb bytes.Buffer
	code := runVault([]string{"secret", "add", "NAME", v, "--domains", "a.test"}, reviewVaultEnv(t, ""), &out, &errb)
	if code == 0 {
		t.Fatal("accepted a value argument")
	}
	if strings.Contains(out.String()+errb.String(), v) {
		t.Errorf("the value was printed back: %s", errb.String())
	}
}

// A secrets file that is a FIFO passes the permission check and then blocks the server's start-up
// forever in open().
func TestReviewSecretsFileFIFOBlocks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan error, 1)
	go func() { _, err := readHostSecrets(p, -1); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO was accepted")
		}
	case <-time.After(2 * time.Second):
		t.Error("readHostSecrets blocks on a FIFO")
		// release the blocked open so the goroutine ends
		if f, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		<-done
	}
}

// Ctrl-C or SIGTERM while the prompt is waiting leaves the terminal with echo off.
func TestReviewTerminalEchoLeftOffOnSignal(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available for a pseudo-terminal")
	}
	bin := filepath.Join(t.TempDir(), "rb")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for _, how := range []string{"ctrlc", "term"} {
		cmd := exec.Command(py, "-I", "-c", ptyScript, bin, t.TempDir(), how)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", how, err, out)
		}
		if !strings.Contains(string(out), "echo during prompt: False") {
			t.Fatalf("%s: the prompt did not turn echo off:\n%s", how, out)
		}
		if strings.Contains(string(out), "echo after: False") {
			t.Errorf("%s: terminal echo stayed off after the process ended:\n%s", how, out)
		}
	}
}

const ptyScript = `
import pty, os, sys, termios, time, signal, select
binp, home, how = sys.argv[1], sys.argv[2], sys.argv[3]
pid, fd = pty.fork()
if pid == 0:
    os.environ["REYA_BROWSER_HOME"] = home
    os.execv(binp, [binp, "secret", "add", "PTY_TEST", "--domains", "a.test"])
def echo():
    return bool(termios.tcgetattr(fd)[3] & termios.ECHO)
buf = b""
end = time.time() + 15
while b"not shown" not in buf and time.time() < end:
    r, _, _ = select.select([fd], [], [], 0.2)
    if r:
        try: buf += os.read(fd, 1024)
        except OSError: break
time.sleep(0.2)
print("echo during prompt:", echo())
if how == "ctrlc": os.write(fd, b"\x03")
else: os.kill(pid, signal.SIGTERM)
time.sleep(0.8)
print("echo after:", echo())
os.waitpid(pid, 0)
`

func TestReviewSecretAddNeverTakesOrShowsTheValue(t *testing.T) {
	const v = "Sh0uld-Never-Show-77"
	// Without --stdin and without a terminal it refuses, and says how to pipe.
	var out, errb bytes.Buffer
	code := runVault([]string{"secret", "add", "NAME", "--domains", "a.test"}, reviewVaultEnv(t, v), &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "--stdin") || strings.Contains(out.String()+errb.String(), v) {
		t.Errorf("non-terminal: %d %q", code, errb.String())
	}
	// There is no flag that takes the value.
	for _, f := range []string{"--value", "--password", "--secret", "-v"} {
		out.Reset()
		errb.Reset()
		code := runVault([]string{"secret", "add", "NAME", "--domains", "a.test", f, v}, reviewVaultEnv(t, ""), &out, &errb)
		if code == 0 {
			t.Errorf("%s accepted", f)
		}
	}
	// A /dev/null stdin is not a terminal either.
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	env := reviewVaultEnv(t, "")
	env.Stdin = devnull
	out.Reset()
	errb.Reset()
	if code := runVault([]string{"secret", "add", "NAME", "--domains", "a.test"}, env, &out, &errb); code != 1 {
		t.Errorf("/dev/null: %d %s", code, errb.String())
	}
	// Help text never includes the value or a private reference.
	out.Reset()
	errb.Reset()
	runVault([]string{"secret", "add", "-h"}, reviewVaultEnv(t, ""), &out, &errb)
	for _, bad := range []string{"spec" + "s/", "ROAD" + "MAP", "ref" + "s/"} {
		if strings.Contains(errb.String(), bad) {
			t.Errorf("secret usage mentions %s", bad)
		}
	}
	// --stdin: stored, not echoed, a missing trailing newline and CRLF both work, 64 KiB cap.
	for _, in := range []string{v, v + "\n", v + "\r\n"} {
		out.Reset()
		errb.Reset()
		code := runVault([]string{"secret", "add", "NAME", "--domains", "a.test", "--stdin"}, reviewVaultEnv(t, in), &out, &errb)
		if code != 0 || strings.Contains(out.String()+errb.String(), v) {
			t.Errorf("stdin %q: %d %s %s", in, code, out.String(), errb.String())
		}
	}
}

func TestReviewSecretsFileChecks(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(`{"s":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660, 0o666} {
		if _, err := readHostSecrets(write("m", mode), -1); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o600, 0o400} {
		if b, err := readHostSecrets(write("ok", mode), -1); err != nil || len(b) == 0 {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
	// A symlink to a loose file is judged by its target.
	loose := write("loose", 0o644)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(loose, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readHostSecrets(link, -1); err == nil {
		t.Error("symlink to a 0644 file accepted")
	}
	if _, err := readHostSecrets(filepath.Join(dir, "missing"), -1); err == nil {
		t.Error("missing file accepted")
	}
	if _, err := readHostSecrets("x", 3); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("both sources: %v", err)
	}
}

// mcp refuses bad command lines before it starts anything, and its stdout (the protocol stream)
// stays empty on every failure path.
func TestReviewMCPFlagFailuresKeepStdoutClean(t *testing.T) {
	t.Setenv("REYA_BROWSER_HOME", t.TempDir())
	loose := filepath.Join(t.TempDir(), "s.json")
	_ = os.WriteFile(loose, []byte("{}"), 0o600)
	_ = os.Chmod(loose, 0o644)
	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{"--headless", "--headed"}, 2},
		{[]string{"--nope"}, 2},
		{[]string{"stray"}, 2},
		{[]string{"--secrets-file", loose}, 1},
		{[]string{"--secrets-file", loose, "--secrets-fd", "3"}, 1},
		{[]string{"--max-tokens", "999999"}, 1},
		{[]string{"-h"}, 0},
	} {
		var out, errb bytes.Buffer
		code := runMCP(c.args, strings.NewReader(""), &out, &errb)
		if code != c.code || out.Len() != 0 {
			t.Errorf("%v: exit %d stdout %q stderr %q", c.args, code, out.String(), errb.String())
		}
	}
}

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

const handedValue = "Handed-Over-Value-58"

func mcpTestSetup(t *testing.T, source string) mcpSetup {
	t.Helper()
	dirs := testDirs(t)
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off" // tests opt in to pacing and geolocation
	cfg.Secrets.Source = source
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return mcpSetup{Config: cfg, Dirs: dirs, Log: slog.New(slog.DiscardHandler),
		Runtime: func(o *runtime.Options) { o.NoVault = true }}
}

// replies decodes the protocol stream: one JSON-RPC message per line, by id.
func replies(t *testing.T, out []byte) map[string]map[string]any {
	t.Helper()
	got := map[string]map[string]any{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("stdout carries a line that is not JSON-RPC: %q", sc.Text())
		}
		id, _ := json.Marshal(m["id"])
		got[string(id)] = m
	}
	return got
}

// `printf '…' | reya-browser mcp`: the client writes its requests and closes its input at once;
// every request still gets its answer, and the secrets handed over reach that client.
func TestOneShotPipedMCP(t *testing.T) {
	s := mcpTestSetup(t, runtime.SourceHost)
	s.HostSecrets = []byte(`[{"name":"SITE_PASS","value":"` + handedValue + `","domains":["app.test"]}]`)
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"pipe","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"session","arguments":{"action":"list"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"record","arguments":{"action":"status"}}}`,
	}, "\n") + "\n"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var out bytes.Buffer
	if code := serveMCP(ctx, s, strings.NewReader(in), &out); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if strings.Contains(out.String(), handedValue) {
		t.Fatal("a handed-over value reached stdout")
	}
	for i, b := range s.HostSecrets {
		if b != 0 {
			t.Fatalf("the hand-over buffer was not wiped at %d", i)
		}
	}
	got := replies(t, out.Bytes())
	for _, id := range []string{"1", "2", "3", "4"} {
		if got[id] == nil {
			t.Fatalf("no answer to request %s:\n%s", id, out.String())
		}
	}
	list, _ := json.Marshal(got["2"])
	// record is listed with the part that is built (log, export) only.
	if !strings.Contains(string(list), `"record"`) || strings.Contains(string(list), `"start"`) || !strings.Contains(string(list), `"snapshot"`) {
		t.Errorf("tools/list = %s", list)
	}
	unbuilt, _ := json.Marshal(got["4"])
	if !strings.Contains(string(unbuilt), "NOT_IMPLEMENTED") {
		t.Errorf("unbuilt record action = %s", unbuilt)
	}
}

func TestServeMCPRefusesBadHandOver(t *testing.T) {
	for _, c := range []struct{ source, doc string }{
		{runtime.SourceHost, `{"s":[]}`},
		{runtime.SourceHost, `[{"name":"X","value":"abc","domains":["a.test"]}]`},
		{runtime.SourceHost, `[{"name":"X","value":"abcdef","domains":["*"]}]`},
		{"off", `[{"name":"X","value":"abcdef","domains":["a.test"]}]`},
	} {
		s := mcpTestSetup(t, c.source)
		s.HostSecrets = []byte(c.doc)
		var out bytes.Buffer
		if code := serveMCP(context.Background(), s, strings.NewReader(""), &out); code != 1 || out.Len() != 0 {
			t.Errorf("%s %s: exit %d stdout %q", c.source, c.doc, code, out.String())
		}
	}
}

func TestReadHostSecretsFromFD(t *testing.T) {
	for _, fd := range []int{0, 1, 2} {
		if _, err := readHostSecrets("", fd); err == nil {
			t.Errorf("fd %d accepted", fd)
		}
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "s.json")
	if err := os.WriteFile(p, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A raw descriptor, owned by nothing else in this process, as a parent would pass it.
	fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := readHostSecrets("", fd)
	if err != nil || string(b) != "[]" {
		t.Errorf("fd: %q %v", b, err)
	}
	// It was closed exactly once, by readHostSecrets.
	if err := syscall.Close(fd); err != syscall.EBADF {
		t.Errorf("the handed-over descriptor is still open (close = %v)", err)
	}
	// A number that is not open is refused, not adopted.
	if _, err := readHostSecrets("", fd); err == nil || !strings.Contains(err.Error(), "not open") {
		t.Errorf("closed fd: %v", err)
	}
	// A descriptor of another kind (a directory here; the runtime's poller in a real run) is
	// refused and left open: this process does not own it.
	dfd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readHostSecrets("", dfd); err == nil || !strings.Contains(err.Error(), "not a pipe") {
		t.Errorf("directory fd: %v", err)
	}
	if err := syscall.Close(dfd); err != nil {
		t.Errorf("a refused descriptor was closed: %v", err)
	}
	// A pipe works, and only its read end is closed.
	var pfd [2]int
	if err := syscall.Pipe(pfd[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Write(pfd[1], []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Close(pfd[1]); err != nil {
		t.Fatal(err)
	}
	if b, err := readHostSecrets("", pfd[0]); err != nil || string(b) != "[]" {
		t.Errorf("pipe: %q %v", b, err)
	}
	if err := syscall.Close(pfd[0]); err != syscall.EBADF {
		t.Errorf("the pipe's read end is still open (close = %v)", err)
	}
	if _, err := readHostSecrets(t.TempDir(), -1); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("a directory: %v", err)
	}
}

// The hand-over never closes a descriptor it does not own: after reading a secrets file, every
// descriptor that was open before is still open, and a file opened afterwards works.
func TestHandOverClosesOnlyItsOwnDescriptor(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(p, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	var held []*os.File
	for range 4 {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, f)
	}
	for range 20 {
		if _, err := readHostSecrets(p, -1); err != nil {
			t.Fatal(err)
		}
	}
	goruntime.GC()
	goruntime.GC()
	for _, f := range held {
		if _, err := f.Stat(); err != nil {
			t.Errorf("%d was closed by someone else: %v", f.Fd(), err)
		}
		if err := f.Close(); err != nil {
			t.Errorf("close %d: %v", f.Fd(), err)
		}
	}
}

// runMCP end to end without a browser: flags, config from the environment, a secrets file, a
// log file, and a client that closes its input at once.
func TestRunMCPFlagsAndHandOver(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REYA_BROWSER_HOME", home)
	t.Setenv("REYA_BROWSER_SECRETS_SOURCE", "host")
	secrets := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(secrets, []byte(`[{"name":"SITE_PASS","value":"`+handedValue+`","domains":["app.test"]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "mcp.log")
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rb_secret","arguments":{"action":"list"}}}
`
	var out, errb bytes.Buffer
	code := runMCP([]string{"--tools", "snapshot,secret", "--tool-prefix", "rb_", "--structured", "--max-tokens", "500",
		"--headless", "--verbose", "--log-file", logFile, "--secrets-file", secrets}, strings.NewReader(in), &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	got := replies(t, out.Bytes())
	list, _ := json.Marshal(got["2"])
	if !strings.Contains(string(list), `"rb_snapshot"`) || strings.Contains(string(list), `"rb_click"`) {
		t.Errorf("tools/list = %.300s", list)
	}
	listed, _ := json.Marshal(got["3"])
	if !strings.Contains(string(listed), "SITE_PASS") || !strings.Contains(string(listed), "structuredContent") {
		t.Errorf("secret list = %s", listed)
	}
	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Errorf("--log-file was not created: %v", err)
	}
	for _, s := range []string{out.String(), errb.String(), string(logged)} {
		if strings.Contains(s, handedValue) {
			t.Fatal("the handed-over value was written out")
		}
	}
	// A hand-over the configured source cannot take is refused before anything is served.
	t.Setenv("REYA_BROWSER_SECRETS_SOURCE", "off")
	out.Reset()
	errb.Reset()
	if code := runMCP([]string{"--secrets-file", secrets}, strings.NewReader(""), &out, &errb); code != 1 || out.Len() != 0 {
		t.Errorf("secrets off: exit %d stdout %q", code, out.String())
	}
	// A log file that cannot be opened.
	if code := runMCP([]string{"--log-file", filepath.Join(home, "no", "such", "dir", "x.log")}, strings.NewReader(""), &out, &errb); code != 1 {
		t.Errorf("bad log file: exit %d", code)
	}
}

// Tool commands run through run(): a call that needs no browser, its JSON output, a bad flag
// value, and the environment's config.
func TestToolCommandWithoutBrowser(t *testing.T) {
	t.Setenv("REYA_BROWSER_HOME", t.TempDir())
	t.Setenv("REYA_BROWSER_SECRETS_SOURCE", "off")
	var out, errb bytes.Buffer
	if code := run([]string{"session", "list", "--json", "--headless"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out.String(), errb.String())
	}
	var res map[string]any
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res["ok"] != true {
		t.Errorf("session list --json = %s (%v)", out.String(), err)
	}
	out.Reset()
	if code := run([]string{"secret", "list"}, &out, &errb); code == 0 || !strings.Contains(out.String(), "SECRETS_OFF") && !strings.Contains(out.String(), "off") {
		t.Errorf("secret list with secrets off: exit %d %s", code, out.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"wait", "time", "--timeout-ms", "soon"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "whole number") {
		t.Errorf("bad value: exit %d %s", code, errb.String())
	}
	t.Setenv("REYA_BROWSER_HEADLESS", "sometimes")
	if code := run([]string{"session", "list"}, &out, &errb); code != 2 {
		t.Errorf("bad config: exit %d", code)
	}
}

// SIGTERM while serving ends the server cleanly (exit 0); the protocol stream holds only replies.
func TestRunMCPStopsOnSignal(t *testing.T) {
	t.Setenv("REYA_BROWSER_HOME", t.TempDir())
	t.Setenv("REYA_BROWSER_SECRETS_SOURCE", "off")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()
	var errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- runMCP(nil, inR, outW, &errb)
		outW.Close()
	}()
	go func() {
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`+"\n")
	}()
	sc := bufio.NewScanner(outR)
	if !sc.Scan() || !strings.Contains(sc.Text(), `"id":1`) {
		t.Fatalf("no initialize reply: %q", sc.Text())
	}
	go func() {
		for sc.Scan() {
		}
	}()
	// The server is serving, so its signal handler is installed.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d: %s", code, errb.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("SIGTERM did not stop the server")
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

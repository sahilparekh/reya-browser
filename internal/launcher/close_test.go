package launcher

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// A process of the browser's group is reported as still running only when it was looked at and
// has not terminated, or could not be looked at at all. One that has terminated but is still
// listed (its object kept by an open handle, ours included) counts as gone, as does a pid that
// names no process or now names another one. An exit code alone is not termination: a process
// whose termination has begun but not finished (a thread still in the kernel) keeps its files.
func TestStillRunning(t *testing.T) {
	alive := groupProcess{PID: 10, Opened: true, InJob: true}
	cases := []struct {
		name string
		in   []groupProcess
		want []int
	}{
		{"none", nil, nil},
		{"running", []groupProcess{alive}, []int{10}},
		{"signalled", []groupProcess{{PID: 11, Opened: true, InJob: true, Signalled: true}}, nil},
		{"exit code set, not yet signalled", []groupProcess{{PID: 12, Opened: true, InJob: true, Exited: true}}, []int{12}},
		{"terminated, still listed because a handle is open", []groupProcess{{PID: 13, Opened: true, InJob: true, Signalled: true, Exited: true}}, nil},
		{"no such pid", []groupProcess{{PID: 14, NotFound: true}}, nil},
		{"pid reused by a process outside the job", []groupProcess{{PID: 15, Opened: true}}, nil},
		{"not openable", []groupProcess{{PID: 16}}, []int{16}},
		{"held open and listed: reported once", []groupProcess{alive, alive}, []int{10}},
		{"mixed", []groupProcess{
			{PID: 1, Opened: true, InJob: true, Signalled: true},
			alive,
			{PID: 2, NotFound: true},
			{PID: 3, Opened: true, InJob: true},
		}, []int{10, 3}},
	}
	for _, c := range cases {
		if got := stillRunning(c.in); !slices.Equal(got, c.want) {
			t.Errorf("%s: stillRunning = %v, want %v", c.name, got, c.want)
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

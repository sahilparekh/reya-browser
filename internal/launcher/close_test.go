package launcher

import (
	"slices"
	"testing"
)

// A process of the browser's group is reported as still running only when it was looked at and
// has not terminated, or could not be looked at at all. One that has terminated but is still
// listed (its object kept by an open handle, ours included) counts as gone, as does a pid that
// names no process or now names another one.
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
		{"exit code set, not yet signalled", []groupProcess{{PID: 12, Opened: true, InJob: true, Exited: true}}, nil},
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

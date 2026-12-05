package events

import "testing"

func TestGlob(t *testing.T) {
	cases := []struct {
		pat, s string
		want   bool
	}{
		{"network.*", "network.request", true},
		{"network.*", "network.", true},
		{"network.*", "networkx", false},
		{"network.*", "tab.opened", false},
		{"tab.opened", "tab.opened", true},
		{"tab.opened", "tab.opened2", false},
		{"*", "anything.at.all", true},
		{"**", "x", true},
		{"*.done", "download.done", true},
		{"*.done", "download.started", false},
		{"a*b*c", "abc", true},
		{"a*b*c", "axxbyyc", true},
		{"a*b*c", "acb", false},
		{"a*a", "a", false},
		{"", "", true},
		{"", "x", false},
	}
	for _, c := range cases {
		g := compileGlob(c.pat)
		if got := g.match(c.s); got != c.want {
			t.Errorf("glob %q on %q = %v, want %v", c.pat, c.s, got, c.want)
		}
	}
}

func TestFilterMatch(t *testing.T) {
	e := Event{Session: "s_a", Tab: "t2", Type: "tab.opened"}
	cases := []struct {
		f    Filter
		want bool
	}{
		{Filter{Session: "s_a"}, true},
		{Filter{Session: "s_b"}, false},
		{Filter{Session: DaemonSession}, false},
		{Filter{Session: AllSessions}, true},
		{Filter{Session: AllSessions, Tab: "t2"}, true},
		{Filter{Session: AllSessions, Tab: "t1"}, false},
		{Filter{Session: "s_a", Types: []string{"network.*", "tab.*"}}, true},
		{Filter{Session: "s_a", Types: []string{"network.*"}}, false},
		{Filter{Session: "s_a", Types: []string{"network.*", "*"}}, true},
	}
	for _, c := range cases {
		if got := c.f.Match(e); got != c.want {
			t.Errorf("%+v.Match = %v, want %v", c.f, got, c.want)
		}
	}
	if !(Filter{}).Match(Event{Type: "browser.launched"}) {
		t.Error("daemon filter should match a daemon event")
	}
}

func TestFilterExclude(t *testing.T) {
	f := Filter{Session: "s", Exclude: []string{"action.*"}}
	if f.Match(Event{Session: "s", Type: "action.done"}) || !f.Match(Event{Session: "s", Type: "tab.opened"}) {
		t.Error("exclude with no types")
	}
	f = Filter{Session: "s", Types: []string{"*"}, Exclude: []string{"action.done"}}
	if f.Match(Event{Session: "s", Type: "action.done"}) || !f.Match(Event{Session: "s", Type: "network.request"}) {
		t.Error("exclude with a star")
	}
}

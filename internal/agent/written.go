package agent

import (
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// What a result lists of sessions and profiles is, for the most part, what agents gave the
// service: names, settings, the reason of a pause, the sites kept for a session or a profile.
// A value is never labelled inside such a text (runtime/written.go). The service is told of
// them when they are given; it is told again here, just before a result that lists them is
// judged and masked, so that what a profile kept from an earlier run of the service, or
// anything not told before, is judged before it is shown.

// noteWritten tells the service of the texts agents gave that v, the data of a result, lists.
func (a *Agent) noteWritten(v any, depth int) {
	switch t := v.(type) {
	case session.Info:
		a.wroteSession(t)
	case *session.Info:
		if t != nil {
			a.wroteSession(*t)
		}
	case []session.Info:
		for _, s := range t {
			a.wroteSession(s)
		}
	case session.ListResult:
		for _, s := range t.Sessions {
			a.wroteSession(s)
		}
	case *session.ListResult:
		if t != nil {
			a.noteWritten(*t, depth)
		}
	case session.PauseInfo:
		a.svc.Wrote(t.Reason, t.Owner)
	case *session.PauseInfo:
		if t != nil {
			a.noteWritten(*t, depth)
		}
	case profile.Info:
		a.wroteProfile(t)
	case *profile.Info:
		if t != nil {
			a.wroteProfile(*t)
		}
	case []profile.Info:
		for _, p := range t {
			a.wroteProfile(p)
		}
	case map[string]any:
		if depth < 4 {
			for _, x := range t {
				a.noteWritten(x, depth+1)
			}
		}
	case []any:
		if depth < 4 {
			for _, x := range t {
				a.noteWritten(x, depth+1)
			}
		}
	}
}

// wroteSession tells the service of what a session is listed with. The address of its tab is
// not among them: that is the tab's, and is judged with the tab.
func (a *Agent) wroteSession(s session.Info) {
	texts := []string{s.Name, s.DownloadDir, s.Error, s.Proxy, s.Key, s.Node}
	if s.Lease != nil {
		texts = append(texts, s.Lease.Owner)
	}
	if p := s.Paused; p != nil {
		texts = append(texts, p.Reason, p.Owner)
	}
	if id := s.Identity; id != nil {
		texts = append(texts, id.Locale, id.Timezone, id.Window)
	}
	texts = append(texts, s.ScriptedSites...)
	a.svc.Wrote(texts...)
	if s.Profile != "" {
		a.svc.WroteProfile(s.Profile, s.Profile)
	}
}

// wroteProfile tells the service of what a profile is listed with.
func (a *Agent) wroteProfile(p profile.Info) {
	texts := []string{p.Name, p.Notes, p.Proxy, p.InUseBy}
	for _, d := range p.Domains {
		texts = append(texts, d.Domain)
	}
	a.svc.WroteProfile(p.Name, texts...)
}

package detect

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// auditMark is a point in the audit log; a run covers the entries after
// its start mark up to its end mark.
type auditMark uint64

func markOf(a *cdp.AuditLog) auditMark {
	e := a.Entries()
	if len(e) == 0 {
		return 0
	}
	return auditMark(e[len(e)-1].Seq)
}

// outrightBan reports whether the policy bans method with no condition and
// no grant (the table in package cdp; nothing is spelled out here).
func outrightBan(method string) bool {
	domain, _, _ := strings.Cut(method, ".")
	for _, r := range cdp.Rules() {
		if r.Grant != 0 || r.Condition != "" {
			continue
		}
		if r.Method == method || r.Method == domain+".*" {
			return true
		}
	}
	return false
}

// summarizeAudit reads the calls made between from and to.
func summarizeAudit(a *cdp.AuditLog, from, to auditMark) AuditSummary {
	entries := a.Entries()
	s := AuditSummary{BannedSent: []string{}, Denied: []string{}}
	if len(entries) > 0 && entries[0].Seq > uint64(from)+1 {
		s.Truncated = true
	}
	banned, denied := map[string]int{}, map[string]int{}
	for _, e := range entries {
		if e.Seq <= uint64(from) || e.Seq > uint64(to) {
			continue
		}
		s.Calls++
		switch {
		case e.Verdict == cdp.VerdictDenied:
			denied[e.Method]++
		case e.Verdict == cdp.VerdictWarned || outrightBan(e.Method):
			// Warned: sent although it breaks a rule (policy mode off).
			banned[e.Method]++
		}
		if e.Grant == cdp.GrantMainWorld && e.Verdict != cdp.VerdictDenied {
			s.MainWorld++
		}
	}
	s.BannedSent, s.Denied = counted(banned), counted(denied)
	return s
}

func counted(m map[string]int) []string {
	out := []string{}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, fmt.Sprintf("%s x%d", k, m[k]))
	}
	return out
}

// auditChecks turns the audit summary into checks.
func auditChecks(s AuditSummary) []Check {
	ck := func(id string, bad bool, ev, note string) Check {
		c := Check{ID: id, Group: "cdp", Status: Pass, Evidence: ev}
		if bad {
			c.Status, c.Note = Fail, note
		}
		return c
	}
	out := []Check{
		ck("cdp.banned-methods", len(s.BannedSent) > 0, fmt.Sprintf("%d calls; banned sent: %v", s.Calls, s.BannedSent),
			"a method pages can detect was sent"),
		ck("cdp.denied-calls", len(s.Denied) > 0, fmt.Sprintf("denied: %v", s.Denied),
			"our own code asked for a method pages can detect (the policy refused it)"),
		ck("cdp.main-world-calls", s.MainWorld > 0, fmt.Sprintf("%d", s.MainWorld),
			"a script ran in, or an object came from, a page's own world"),
	}
	if s.Truncated {
		out = append(out, Check{ID: "cdp.audit-complete", Group: "cdp", Status: Fail, Evidence: "the audit ring overflowed",
			Note: "the run made more calls than the audit log keeps; raise its capacity"})
	} else {
		out = append(out, Check{ID: "cdp.audit-complete", Group: "cdp", Status: Pass, Evidence: "every call of the run was audited"})
	}
	return out
}

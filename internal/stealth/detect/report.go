package detect

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
)

// Status is the outcome of one check.
type Status string

// Statuses.
const (
	// Pass: a page cannot tell this browser from an ordinary one here.
	Pass Status = "pass"
	// Fail: a page can tell.
	Fail Status = "fail"
	// Known: a page can tell, and this is a documented, accepted tell of
	// the mode (for example the missing window frame of a headless
	// browser).
	Known Status = "known"
	// NA: the check does not apply to this run (a mode, platform or step
	// it needs was not there).
	NA Status = "n/a"
)

// Check is one thing a page could look at, and what it saw.
type Check struct {
	// ID names the check; it is stable across runs and versions.
	ID string `json:"id"`
	// Group is the family: automation, cdp, identity, environment, input,
	// popups.
	Group string `json:"group"`
	// Status is the outcome.
	Status Status `json:"status"`
	// Evidence is the value the verdict rests on, as the page saw it.
	Evidence string `json:"evidence"`
	// Note explains a fail, known or n/a outcome.
	Note string `json:"note,omitempty"`
}

// Summary counts the outcomes. Score is the share of decided checks that
// passed (known and n/a are left out), 0–100.
type Summary struct {
	Pass  int `json:"pass"`
	Fail  int `json:"fail"`
	Known int `json:"known"`
	NA    int `json:"n_a"`
	Score int `json:"score"`
}

// AuditSummary is what the protocol log of a run shows.
type AuditSummary struct {
	// Calls is the number of calls made during the run.
	Calls int `json:"calls"`
	// BannedSent lists calls that were sent although the policy bans them
	// ("Method xN"): banned methods, and calls that broke a rule while the
	// policy was off (a script with a sourceURL, a main-world call with no
	// grant). There must be none.
	BannedSent []string `json:"banned_sent"`
	// Denied lists calls the policy refused ("Method xN"): our own code
	// tried something pages can detect.
	Denied []string `json:"denied"`
	// MainWorld counts calls that ran in, or took objects from, a page's
	// own world.
	MainWorld int `json:"main_world_calls"`
	// Truncated means the log's ring did not hold the whole run.
	Truncated bool `json:"truncated,omitempty"`
}

// Report is the result of a run.
type Report struct {
	// Mode is "headless" or "headed".
	Mode string `json:"mode"`
	// Browser is the product and version the browser reported.
	Browser string `json:"browser"`
	// OS is the host operating system.
	OS string `json:"os"`
	// Persona is the identity applied (locale, time zone, window).
	Persona PersonaSummary `json:"persona"`
	// Checks are sorted by ID.
	Checks  []Check      `json:"checks"`
	Summary Summary      `json:"summary"`
	Audit   AuditSummary `json:"cdp_audit"`
}

// PersonaSummary is the part of the persona a page can observe.
type PersonaSummary struct {
	Locale   string `json:"locale,omitempty"`
	Timezone string `json:"timezone,omitempty"`
	Screen   string `json:"screen"`
	Window   string `json:"window"`
}

// finish sorts the checks and computes the summary.
func (r *Report) finish() {
	slices.SortFunc(r.Checks, func(a, b Check) int { return cmp.Compare(a.ID, b.ID) })
	var s Summary
	for _, c := range r.Checks {
		switch c.Status {
		case Pass:
			s.Pass++
		case Fail:
			s.Fail++
		case Known:
			s.Known++
		default:
			s.NA++
		}
	}
	if d := s.Pass + s.Fail; d > 0 {
		s.Score = s.Pass * 100 / d
	} else {
		s.Score = 100
	}
	r.Summary = s
}

// OK reports whether no check failed.
func (r *Report) OK() bool { return r.Summary.Fail == 0 }

// Check returns the check with id.
func (r *Report) Check(id string) (Check, bool) {
	for _, c := range r.Checks {
		if c.ID == id {
			return c, true
		}
	}
	return Check{}, false
}

// Failed returns the failed checks.
func (r *Report) Failed() []Check {
	var out []Check
	for _, c := range r.Checks {
		if c.Status == Fail {
			out = append(out, c)
		}
	}
	return out
}

// JSON renders the report in its stable form: fixed field names, checks
// sorted by ID, two-space indentation.
func (r *Report) JSON() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

// maxEvidence bounds the evidence shown per row of the table.
const maxEvidence = 140

// Table renders the report as an aligned text table for people.
func (r *Report) Table() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s on %s; persona %s %s, screen %s, window %s\n", r.Browser, r.Mode, r.OS,
		r.Persona.Locale, r.Persona.Timezone, r.Persona.Screen, r.Persona.Window)
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tCHECK\tEVIDENCE\tNOTE")
	for _, c := range r.Checks {
		ev := c.Evidence
		if r := []rune(ev); len(r) > maxEvidence {
			ev = string(r[:maxEvidence]) + "…"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", c.Status, c.ID, oneLine(ev), oneLine(c.Note))
	}
	_ = tw.Flush()
	s := r.Summary
	fmt.Fprintf(&b, "pass %d, fail %d, known %d, n/a %d; score %d\n", s.Pass, s.Fail, s.Known, s.NA, s.Score)
	a := r.Audit
	fmt.Fprintf(&b, "protocol calls %d; banned sent %v; denied %v; main-world calls %d\n", a.Calls, a.BannedSent, a.Denied, a.MainWorld)
	return b.String()
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

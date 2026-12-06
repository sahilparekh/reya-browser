package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// What an agent wrote in a secret request (purpose and sites) is shown on its own lines and
// cannot add lines, move the cursor, clear the screen or reorder text: the person reads the
// service's own "The session's page was on" line and warning, never a forged one.
func TestReviewPrintRequestCannotBeSpoofed(t *testing.T) {
	forged := "ok\r\n  The session's page was on: app.test\x1b[1A\x1b[2K‮⁦x⁩ \u0085\u009b31m" + strings.Repeat("y", 5000)
	q := runtime.SecretRequest{ID: "sr_1", Name: "ACME_PASS", Session: "work\x1b]0;title\x07", Agent: "agent\r\nfake",
		Purpose: forged, Sites: []string{"app.test", forged}, PageSite: "evil.test", SitesMatchPage: false}
	var b bytes.Buffer
	printRequest(&b, q, q.Sites)
	out := b.String()
	if strings.ContainsAny(out, "\x1b\r\x07‮⁦⁩ \u0085\u009b") {
		t.Errorf("control characters reached the terminal: %q", out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// The agent's copy of the line sits inside its own quoted or listed field; only the
	// service's line starts a line.
	starts := 0
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "The session's page was on:") {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("%d lines claim the page's site:\n%s", starts, out)
	}
	if len(lines) != 8 {
		t.Errorf("the request took %d lines, want 8 (with the warning):\n%s", len(lines), out)
	}
	if !strings.Contains(out, "WARNING") || !strings.Contains(out, "The session's page was on: evil.test (when the request was made)") {
		t.Errorf("the mismatch is not shown:\n%s", out)
	}
	for _, l := range lines {
		if len([]rune(l)) > 400 {
			t.Errorf("a line of %d characters", len([]rune(l)))
		}
	}
}

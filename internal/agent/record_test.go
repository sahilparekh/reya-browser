package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/record"
)

// The agent's log keeps the newest entries within its budget and says how many it left out.
func TestRenderLogBudget(t *testing.T) {
	if got := renderLog(nil, 100); !strings.Contains(got, "no actions") {
		t.Fatalf("empty: %q", got)
	}
	var es []record.Entry
	for i := 1; i <= 40; i++ {
		es = append(es, record.Entry{ID: "a_" + strings.Repeat("0", 5) + string(rune('0'+i%10)), Seq: int64(i), TS: time.Unix(int64(i), 0),
			Tool: "click", OK: true, MS: 5, URLAfter: "https://app.test/" + strings.Repeat("p", 60),
			Targets: []record.Target{{Desc: `@e4 button "Echo"`}}})
	}
	step := 2
	es = append(es, record.Entry{ID: "a_000041", Parent: "a_000040", Step: &step, Tool: "fill", Error: &record.Error{Code: "STALE_REF"}})
	got := renderLog(es, 200)
	lines := strings.Split(got, "\n")
	if !strings.HasPrefix(lines[0], "(") || !strings.Contains(lines[0], "older entries left out") {
		t.Fatalf("no note of the cut: %q", lines[0])
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "step 2 fill · error STALE_REF") || !strings.HasPrefix(last, "  ") {
		t.Fatalf("last line %q", last)
	}
	if len(got) > 200*4+200 {
		t.Fatalf("over budget: %d chars", len(got))
	}
	if !strings.Contains(lines[1], `click @e4 button "Echo" · ok 5ms`) {
		t.Fatalf("line %q", lines[1])
	}
}

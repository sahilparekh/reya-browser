package runtime

import (
	"testing"

	"github.com/sahilparekh/reya-browser/internal/tabs"
)

// Links between tabs are never undone, and reach through tabs that closed.
func TestCoverLinksAreSticky(t *testing.T) {
	var c coverState
	c.union("t2", "t3") // t2 opened t3
	c.union("t3", "t4") // t3 opened t4, then closed
	c.union("t5", "t5")
	if c.find("t2") != c.find("t4") {
		t.Error("t2 and t4 are not linked through t3")
	}
	if c.find("t5") == c.find("t2") {
		t.Error("an unrelated tab is linked")
	}
}

// A tab whose origin cannot be told: no opener and not the agent's, or an opener guessed from
// timing. A tab the agent opened, a popup, and a prerendered page swapped in for a tab can.
func TestUntraced(t *testing.T) {
	for _, c := range []struct {
		l    tabs.TabLine
		want bool
	}{
		{tabs.TabLine{ID: "t2", Origin: tabs.OriginAgent}, false},
		{tabs.TabLine{ID: "t3", Opener: "t2", Origin: tabs.OriginPage}, false},
		{tabs.TabLine{ID: "t4", Pred: "t2", Origin: tabs.OriginUser}, false},
		{tabs.TabLine{ID: "t5", Origin: tabs.OriginUser}, true},
		{tabs.TabLine{ID: "t6", Origin: tabs.OriginPage}, true},
		{tabs.TabLine{ID: "t7", Opener: "t2", Inferred: true, Origin: tabs.OriginPage}, true},
		{tabs.TabLine{ID: "t8", Origin: tabs.OriginUser, Closed: true}, false},
		{tabs.TabLine{ID: "t9", Origin: tabs.OriginUser, Pending: true}, false},
	} {
		if got := untraced(c.l); got != c.want {
			t.Errorf("%+v: untraced = %v, want %v", c.l, got, c.want)
		}
	}
}

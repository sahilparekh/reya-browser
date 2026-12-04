package tabs

import (
	"strings"
	"testing"
)

func TestNoticeTexts(t *testing.T) {
	cases := []struct{ got, want string }{
		{textTabOpened("t2", "t1", KindPopup, OriginPage, "https://idp.test/oauth/authorize", true),
			"t2 popup opened by t1: https://idp.test/oauth/authorize — you are now on t2"},
		{textTabOpened("t3", "t2", KindTab, OriginPage, "https://a.test/", false),
			"t3 tab opened by t2: https://a.test/ — not followed; tabs(action=switch, tab=t3) to use it"},
		{textTabOpened("t4", "", KindTab, OriginUser, "", false),
			"t4 tab opened outside the agent: about:blank — not followed; tabs(action=switch, tab=t4) to use it"},
		{textTabClosed("t2", "page", "t1", "https://app.test/dashboard"),
			"t2 closed itself; back on t1, now at https://app.test/dashboard"},
		{textTabClosed("t5", "agent", "", ""), "t5 closed"},
		{textTabOpenedClosed("t3", "t1", "https://app.test/export", "t1", "https://app.test/", []string{"dl1"}),
			"t3 (opened by t1 at https://app.test/export) opened and closed by itself; it started download dl1; you are on t1, now at https://app.test/"},
		{textBurst("t1", []burstTab{{"t3", "https://a.test/"}, {"t4", "https://b.test/"}}),
			"the action on t1 opened 2 new tabs t3 (https://a.test/), t4 (https://b.test/); still on t1 — tabs(action=switch, tab=…) to the one you need"},
		{textDialogOpened("j1", "confirm", "t1", "Delete invoice #42?"),
			"j1 confirm on t1: 'Delete invoice #42?' — dialog(action=accept|dismiss)"},
		{textDialogAuto("alert", "t1", PolicyAccept, "Saved"), "alert on t1 was accepted automatically: 'Saved'"},
		{textDownloadDone("dl1", "report.csv", 2150, "/d/report.csv"), "dl1 report.csv (2.1 KB) → /d/report.csv"},
		{textPopupBlocked("t1", "https://x.test/", false),
			"a popup from t1 to https://x.test/ was blocked (it was not opened by a click) — click the control that opens it, or tabs(action=new, url=…)"},
		{textChooser("c1", "t1", "selectMultiple"),
			"c1: the page on t1 asks for files — upload with paths, or dialog(action=accept, id=c1, paths=[…])"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("\n got %q\nwant %q", c.got, c.want)
		}
	}
	long := textDialogOpened("j2", "alert", "t1", strings.Repeat("x", 500))
	if len([]rune(long)) > 250 {
		t.Errorf("a long message is not clipped: %d runes", len([]rune(long)))
	}
	if got := humanBytes(3 << 20); got != "3.0 MB" {
		t.Errorf("humanBytes = %q", got)
	}
}

func TestCompact(t *testing.T) {
	opened := Notice{Seq: 1, Type: EventTabOpened, Tab: "t2", Data: map[string]any{"opener": "t1", "url": "https://a.test/"}}
	other := Notice{Seq: 2, Type: EventDialogAuto, Tab: "t1"}
	closed := Notice{Seq: 3, Type: EventTabClosed, Tab: "t2", Data: map[string]any{"by": "page", "returned_to": "t1", "opener_url": "https://app.test/"}}
	got := compact([]Notice{opened, other, closed})
	if len(got) != 2 || got[0].Seq != 2 || got[1].Data["opened_and_closed"] != true || !strings.Contains(got[1].Text, "opened and closed by itself") {
		t.Fatalf("compact = %+v", got)
	}
	// A burst notice replaces the single notices of the tabs it lists.
	first := Notice{Seq: 1, Type: EventTabOpened, Tab: "t2", Data: map[string]any{"followed": true}}
	burst := Notice{Seq: 2, Type: EventTabOpened, Tab: "t3", Data: map[string]any{"burst": []string{"t2", "t3"}}}
	got = compact([]Notice{first, burst})
	if len(got) != 1 || got[0].Seq != 2 {
		t.Fatalf("burst compact = %+v", got)
	}
	// Unrelated notices are untouched.
	if got := compact([]Notice{other}); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
}

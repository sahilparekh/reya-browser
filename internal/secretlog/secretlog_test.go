package secretlog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

const planted = "Planted-Value-7731"

func TestAppendReadAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	l, err := Open(dir, Options{Mask: func(s string) string { return strings.ReplaceAll(s, planted, "[secret:X]") },
		Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []Entry{
		{Action: ActionRequested, Name: "ACME_PASS", Session: "work", Site: "acme.test"},
		{Action: ActionProvided, Name: "ACME_PASS", Session: "work", Detail: "host"},
		// A value that slipped into a field is masked; control characters cannot forge a line.
		{Action: ActionUsed, Name: "ACME_PASS", Session: "work\n{\"forged\":1}", Site: "https://acme.test/?q=" + planted},
	} {
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Stat(l.Path())
	if err != nil || permtest.Perm(t, l.Path()) != 0o600 {
		t.Fatalf("file mode = %v %v", fi.Mode(), err)
	}
	if permtest.Perm(t, dir) != 0o700 {
		t.Errorf("dir mode = %v", permtest.Perm(t, dir))
	}
	raw, _ := os.ReadFile(l.Path())
	if strings.Contains(string(raw), planted) || strings.Count(string(raw), "\n") != 3 {
		t.Fatalf("log = %s", raw)
	}
	es, skipped, err := Read(dir, 0)
	if err != nil || skipped != 0 || len(es) != 3 {
		t.Fatalf("read = %+v %d %v", es, skipped, err)
	}
	if es[0].Action != ActionRequested || es[0].Name != "ACME_PASS" || !es[0].Time.Equal(now) || es[2].Session != `work {"forged":1}` {
		t.Errorf("entries = %+v", es)
	}
}

func TestRotation(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, Options{MaxBytes: 400, Keep: 2})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if err := l.Append(Entry{Action: ActionUsed, Name: fmt.Sprintf("S_%02d", i), Session: "work", Site: "app.test"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{l.Path(), l.Path() + ".1", l.Path() + ".2"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if fi.Size() > 400 || permtest.Perm(t, p) != 0o600 {
			t.Errorf("%s: %d bytes, mode %v", p, fi.Size(), fi.Mode())
		}
	}
	if _, err := os.Stat(l.Path() + ".3"); err == nil {
		t.Error("more rotated files than kept")
	}
	es, _, err := Read(dir, 2)
	if err != nil || len(es) == 0 || len(es) >= 40 {
		t.Fatalf("read %d entries: %v", len(es), err)
	}
	// Oldest first, ending with the newest entry, with nothing out of order.
	if es[len(es)-1].Name != "S_39" {
		t.Errorf("last = %+v", es[len(es)-1])
	}
	for i := 1; i < len(es); i++ {
		if es[i].Name <= es[i-1].Name {
			t.Fatalf("out of order at %d: %s after %s", i, es[i].Name, es[i-1].Name)
		}
	}
	var nilLog *Log
	if err := nilLog.Append(Entry{}); err != nil {
		t.Error(err)
	}
}

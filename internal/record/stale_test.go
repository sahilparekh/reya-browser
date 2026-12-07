package record

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// Commands logged before the service learned a value are left out of an agent's read of the
// log and of its export, whatever they hold, and counted; a reader that does not ask (the
// operator's) gets all of them; the event of each command carries the command's stamp.
func TestActionsFromBeforeAChangeAreNotRead(t *testing.T) {
	known := epoch.New()
	bus := events.New(events.Config{Known: known})
	defer bus.Close()
	s := openStore(t, func(o *Options) { o.Bus = bus })
	add := func(tool, url string, stamp uint64) {
		t.Helper()
		if _, _, err := s.Append(ref, &Entry{Tool: tool, Args: json.RawMessage(`{"url":"` + url + `"}`), OK: true, Stamp: stamp}); err != nil {
			t.Fatal(err)
		}
	}
	tools := func(pg Page) []string {
		var out []string
		for _, e := range pg.Entries {
			out = append(out, e.Tool)
		}
		return out
	}
	add("open", "https://a.test/?g=1+2+3", known.Now())
	add("click", "https://a.test/?g=4+5+6", known.Now())
	began := known.Now() // a command that began before the change and is logged after it
	known.Begin()()
	add("fill", "https://a.test/late", began)
	add("read", "https://a.test/after", known.Now())

	pg, err := s.Read(ref.ID, Query{Fresh: known.Fresh})
	if err != nil || !slices.Equal(tools(pg), []string{"read"}) || pg.Hidden != 3 || pg.Next != 4 {
		t.Fatalf("an agent's read: %v, hidden %d, next %d, err %v; want [read], 3, 4", tools(pg), pg.Hidden, pg.Next, err)
	}
	// The cursor moves past what was left out: the next read does not count it again.
	if pg, err := s.Read(ref.ID, Query{Fresh: known.Fresh, After: 2}); err != nil || !slices.Equal(tools(pg), []string{"read"}) || pg.Hidden != 1 {
		t.Fatalf("an agent's read after 2: %v, hidden %d, err %v; want [read], 1", tools(pg), pg.Hidden, err)
	}
	if pg, err := s.Read(ref.ID, Query{}); err != nil || len(pg.Entries) != 4 || pg.Hidden != 0 {
		t.Fatalf("the operator's read: %v, hidden %d, err %v", tools(pg), pg.Hidden, err)
	}

	// The events of the commands are stale with them.
	if p := bus.Read(events.Filter{Session: ref.ID, Types: []string{EventActionDone}}, 0, 0); len(p.Events) != 1 || p.Hidden != 3 {
		t.Fatalf("an agent's read of the events: %d events, %d hidden; want 1, 3", len(p.Events), p.Hidden)
	}

	export := func(o ExportOptions) (Manifest, string) {
		t.Helper()
		var buf bytes.Buffer
		o.Version = "test"
		man, err := s.Export(context.Background(), ref.ID, &buf, o)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range zr.File {
			if f.Name == "actions.jsonl" {
				rc, _ := f.Open()
				b, _ := io.ReadAll(rc)
				_ = rc.Close()
				return man, string(b)
			}
		}
		t.Fatal("no actions.jsonl in the archive")
		return man, ""
	}
	man, lines := export(ExportOptions{Fresh: known.Fresh})
	if man.Contents.Actions != 1 || strings.Contains(lines, "g=") || strings.Contains(lines, "/late") || !strings.Contains(lines, "/after") {
		t.Fatalf("an agent's export holds %d actions:\n%s", man.Contents.Actions, lines)
	}
	if !slices.ContainsFunc(man.Notes, func(n string) bool { return strings.HasPrefix(n, "3 earlier actions left out") }) {
		t.Fatalf("an agent's export does not say what it left out: %v", man.Notes)
	}
	if man, lines := export(ExportOptions{}); man.Contents.Actions != 4 || !strings.Contains(lines, "g=1+2+3") {
		t.Fatalf("the operator's export holds %d actions:\n%s", man.Contents.Actions, lines)
	}

	// A log this run of the program did not write has no stamps: none of it is fresh.
	s2, err := Open(Options{Root: s.Root(), Masker: fakeMasker{}})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if pg, err := s2.Read(ref.ID, Query{Fresh: known.Fresh}); err != nil || len(pg.Entries) != 0 || pg.Hidden != 4 {
		t.Fatalf("a log from an earlier run, read for an agent: %v, hidden %d, err %v; want none, 4", tools(pg), pg.Hidden, err)
	}
}

package record

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/page"
)

// fragMasker hides the starts and ends of typed secrets, as the service's masker does once a
// secret was typed in a live session.
type fragMasker struct{ f *page.FragmentSet }

func (m fragMasker) MaskString(s string) string { return m.f.Mask(s) }
func (m fragMasker) MaskBytes(b []byte) []byte  { return m.f.MaskBytes(b) }

// The store's own fields (numbering, times, sizes) are not text anyone wrote: a run of digits in
// them that happens to be the end of a typed secret ("…9931") is not hidden, and the entry is
// read back whole. Masking them used to turn the timestamp into a label the reader could not
// decode, and the entry vanished from the log.
func TestOwnFieldsAreNotMasked(t *testing.T) {
	f := page.NewFragmentSet()
	f.Add("s_abc234", "VPASS", "Vq7+Rec/rd=Vault&Secret-9931")
	s := openStore(t, func(o *Options) { o.Masker = fragMasker{f} })
	ts := time.Date(2026, 12, 6, 9, 33, 36, 799312400, time.UTC)
	n := 19931
	for i := range 3 {
		e := &Entry{TS: ts.Add(time.Duration(i) * time.Second), Tool: "click", Source: SourceReplay, Replay: "r_1:s5", MS: 99310 + int64(i), OK: true,
			Step: &n, URLAfter: "https://app.test/9931x",
			Result: &Result{TextBytes: 9931, DataBytes: 29931, Snapshot: &Snapshot{Kind: "aria", Refs: 9931, Bytes: 99312},
				Artifacts: []Artifact{{Kind: "trace", Path: "/tmp/x", Bytes: 199310}}}}
		if _, _, err := s.Append(ref, e); err != nil {
			t.Fatal(err)
		}
	}
	pg, err := s.Read(ref.ID, Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pg.Entries) != 3 {
		t.Fatalf("%d entries read back: %+v", len(pg.Entries), pg.Entries)
	}
	for i, e := range pg.Entries {
		if !e.TS.Equal(ts.Add(time.Duration(i)*time.Second)) || e.MS != 99310+int64(i) || e.Seq != int64(i+1) || e.Step == nil || *e.Step != n ||
			e.Source != SourceReplay || e.Replay != "r_1:s5" || e.Result == nil || e.Result.TextBytes != 9931 || e.Result.DataBytes != 29931 ||
			e.Result.Snapshot == nil || e.Result.Snapshot.Refs != 9931 || e.Result.Snapshot.Bytes != 99312 ||
			len(e.Result.Artifacts) != 1 || e.Result.Artifacts[0].Bytes != 199310 {
			t.Errorf("entry %d read back changed: %+v %+v", i, e, e.Result)
		}
		// Text from outside is still masked.
		if strings.Contains(e.URLAfter, "9931") || !strings.Contains(e.URLAfter, "[secret:…VPASS]") {
			t.Errorf("entry %d url: %q", i, e.URLAfter)
		}
	}

	// A line an older build wrote with a label in its timestamp is read back as a withheld entry,
	// not left out.
	m, _ := s.Find(ref.ID)
	bad := `{"v":1,"id":"a_000004","seq":4,"session":"s_abc234","ts":"2026-12-06T09:33:36.7[secret:…VPASS]4Z","source":"replay","tool":"click","ms":3,"ok":true}` + "\n"
	fh, err := os.OpenFile(filepath.Join(m.Dir, "actions.jsonl"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(bad); err != nil {
		t.Fatal(err)
	}
	_ = fh.Close()
	pg, err = s.Read(ref.ID, Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pg.Entries) != 4 {
		t.Fatalf("%d entries read back with an undecodable line", len(pg.Entries))
	}
	if e := pg.Entries[3]; e.Seq != 4 || e.Tool != "click" || len(e.Notes) != 1 || !strings.Contains(e.Notes[0], "withheld") {
		t.Errorf("the undecodable line read back as %+v", e)
	}
}

// The same for the DOM recording: a batch whose time holds the end of a typed secret is read back
// (and exported) with its time, and a line an older build stored with a label in its time is
// read back as a withheld marker instead of being left out.
func TestDOMTimeIsNotMasked(t *testing.T) {
	f := page.NewFragmentSet()
	f.Add("s_abc234", "VPASS", "Vq7+Rec/rd=Vault&Secret-9931")
	s := openStore(t, func(o *Options) { o.Masker = fragMasker{f} })
	at := time.Date(2026, 12, 6, 9, 33, 36, 799312000, time.UTC)
	if r, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Doc: "d1", At: at, Events: snapshotEvents("renders 0")}); err != nil || r != DOMStored {
		t.Fatalf("snapshot: %v %v", r, err)
	}
	if r, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Doc: "d1", At: at.Add(time.Second), Events: incEvents("renders 1")}); err != nil || r != DOMStored {
		t.Fatalf("increment: %v %v", r, err)
	}
	s.MarkDOM(ref.ID, "t1", at, DOMTagAction, map[string]any{"id": "a_000001"})
	pg, err := s.ReadDOM(ref.ID, DOMQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pg.Batches) != 3 {
		t.Fatalf("%d lines read back: %s", len(pg.Batches), pg.Batches)
	}
	for i, b := range pg.Batches {
		var l domLine
		if err := json.Unmarshal(b, &l); err != nil || l.Seq != int64(i+1) || l.TS.IsZero() {
			t.Errorf("line %d: %v %s", i, err, b)
		}
	}
	if !strings.Contains(string(pg.Batches[1]), "renders 1") {
		t.Errorf("the increment: %s", pg.Batches[1])
	}

	// An older build's line, with a label in its time.
	s.End(ref.ID)
	m, _ := s.Find(ref.ID)
	old := filepath.Join(m.Dir, "dom", "000000000100.jsonl.gz")
	fh, err := os.OpenFile(old, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(fh)
	_, _ = zw.Write([]byte(`{"seq":100,"ts":"2026-12-06T09:33:36.7[secret:…VPASS]2Z","tab":"t1","events":[{"type":3,"timestamp":1796549616799,"data":{"source":0}}]}` + "\n"))
	_ = zw.Close()
	_ = fh.Close()
	pg, err = s.ReadDOM(ref.ID, DOMQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(pg.Batches); n != 4 || !strings.Contains(string(pg.Batches[3]), DOMTagWithheld) || !strings.Contains(string(pg.Batches[3]), `"seq":100`) ||
		!strings.Contains(string(pg.Batches[3]), "1796549616799") {
		t.Errorf("the older line read back as %s", pg.Batches[n-1])
	}
}

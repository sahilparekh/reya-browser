package record

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// learningMasker hides the values it has been told about; values can be added later, as the
// service's masker learns host secrets granted later and secrets added to the vault later.
type learningMasker struct {
	mu   sync.Mutex
	vals []string
}

func (m *learningMasker) learn(v string) {
	m.mu.Lock()
	m.vals = append(m.vals, v)
	m.mu.Unlock()
}

func (m *learningMasker) MaskString(s string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.vals {
		s = strings.ReplaceAll(s, v, "[secret:X]")
	}
	return s
}

func (m *learningMasker) MaskBytes(b []byte) []byte { return []byte(m.MaskString(string(b))) }

// An entry is masked once, when it is written. A value the masker learns afterwards (a host
// secret granted later, a secret added to the vault after the page showed it) stays in the
// clear in actions.jsonl, and Export copies the lines as they are, although the store holds the
// masker: the exported trace holds a value the masker hides everywhere else at the time of the
// export (its events.jsonl is masked again on export; the action log is not).
func TestReviewExportDoesNotMaskAgain(t *testing.T) {
	m := &learningMasker{}
	s := openStore(t, func(o *Options) { o.Masker = m })
	if _, _, err := s.Append(ref, &Entry{Tool: "open", URLAfter: "https://app.test/?k=" + canary, OK: true}); err != nil {
		t.Fatal(err)
	}
	m.learn(canary)
	var buf bytes.Buffer
	if _, err := s.Export(context.Background(), ref.ID, &buf, ExportOptions{}); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		if strings.Contains(string(b), canary) {
			t.Errorf("the exported %s holds a value the masker hides at export time", f.Name)
		}
	}
}

// A write that fails part-way (the disk filled up, a file size limit) leaves the start of a line
// without its newline in actions.jsonl, and the store keeps appending to the same file: the next
// entry is glued to that partial line, the result is not JSON, and Read and Export drop both.
// One failed write costs the following, successfully written entry too.
func TestReviewPartialWriteSwallowsNextEntry(t *testing.T) {
	s := openStore(t, nil)
	if _, _, err := s.Append(ref, &Entry{Tool: "open", OK: true}); err != nil {
		t.Fatal(err)
	}
	m, _ := s.Find(ref.ID)
	log := filepath.Join(m.Dir, "actions.jsonl")
	fi, err := os.Stat(log)
	if err != nil {
		t.Fatal(err)
	}

	// Let the file grow by 40 more bytes only: the next line is written in part.
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skip(err)
	}
	lim := old
	lim.Cur = uint64(fi.Size() + 40)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
		t.Skip(err)
	}
	_, _, werr := s.Append(ref, &Entry{Tool: "click", Args: json.RawMessage(`{"target":"` + strings.Repeat("a", 200) + `"}`), OK: true})
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if werr == nil {
		t.Skip("the write did not fail")
	}

	id, _, err := s.Append(ref, &Entry{Tool: "snapshot", OK: true})
	if err != nil {
		t.Fatal(err)
	}
	pg, err := s.Read(ref.ID, Query{})
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, e := range pg.Entries {
		got = append(got, e.ID+" "+e.Tool)
	}
	if len(pg.Entries) != 2 || pg.Entries[1].ID != id {
		t.Errorf("after a failed write the next entry %s was lost; read back: %v", id, got)
	}
}

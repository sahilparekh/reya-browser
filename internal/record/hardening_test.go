package record

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// stoppingMasker is fakeMasker that can stop working, as the service's does once its secret
// sources close.
type stoppingMasker struct {
	fakeMasker
	off atomic.Bool
}

func (m *stoppingMasker) Ready() bool { return !m.off.Load() }

// While the masker does not work nothing is written or read back as it is: entries are withheld,
// and no new recording is started.
func TestMaskerStoppedWithholds(t *testing.T) {
	m := &stoppingMasker{}
	s := openStore(t, func(o *Options) { o.Masker = m })
	if _, _, err := s.Append(ref, &Entry{Tool: "open", URLAfter: "https://app.test/?k=abc", OK: true}); err != nil {
		t.Fatal(err)
	}
	m.off.Store(true)
	if _, _, err := s.Append(ref, &Entry{Tool: "click", URLAfter: "https://app.test/?k=late", OK: true}); err != nil {
		t.Fatal(err)
	}
	other := SessionRef{ID: "s_new999"}
	if _, _, err := s.Append(other, &Entry{Tool: "open"}); err == nil {
		t.Error("a new recording was started without a working masker")
	}
	raw, _ := os.ReadFile(filepath.Join(s.Root(), ref.ID, "actions.jsonl"))
	if strings.Contains(string(raw), "late") || !strings.Contains(string(raw), "entry withheld") {
		t.Errorf("written without a masker:\n%s", raw)
	}
	pg, _ := s.Read(ref.ID, Query{})
	for _, e := range pg.Entries {
		if e.URLAfter != "" || len(e.Notes) != 1 {
			t.Errorf("read back without a masker: %+v", e)
		}
	}
	m.off.Store(false)
	if pg, _ := s.Read(ref.ID, Query{}); len(pg.Entries) != 2 || pg.Entries[0].URLAfter == "" {
		t.Errorf("read back with the masker: %+v", pg.Entries)
	}
}

// A rotation whose rename fails keeps the log writable; a rotation while the log is read never
// hides a part from the reader.
func TestRotationFailureAndConcurrentReads(t *testing.T) {
	s := openStore(t, func(o *Options) { o.MaxFileBytes = 400 })
	big := json.RawMessage(`{"text":"` + strings.Repeat("a", 150) + `"}`)
	if _, _, err := s.Append(ref, &Entry{Tool: "fill", Args: big}); err != nil {
		t.Fatal(err)
	}
	m, _ := s.Find(ref.ID)
	// actions.1.jsonl cannot be created: a non-empty directory is in the way.
	if err := os.MkdirAll(filepath.Join(m.Dir, "actions.1.jsonl", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, _, err := s.Append(ref, &Entry{Tool: "fill", Args: big}); err != nil {
			t.Fatalf("after a failed rotation: %v", err)
		}
	}
	if err := os.RemoveAll(filepath.Join(m.Dir, "actions.1.jsonl")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 200 {
			if _, _, err := s.Append(ref, &Entry{Tool: "fill", Args: big}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 100 {
		pg, err := s.Read(ref.ID, Query{})
		if err != nil {
			t.Fatal(err)
		}
		for i, e := range pg.Entries {
			if e.Seq != int64(i+1) {
				t.Fatalf("a read during rotation missed entries: position %d holds %d", i, e.Seq)
			}
		}
	}
	wg.Wait()
	if pg, _ := s.Read(ref.ID, Query{}); len(pg.Entries) != 206 {
		t.Errorf("read %d of 206", len(pg.Entries))
	}
}

// A log that cannot be opened is not tried again on every command, and leaves no directory.
func TestFailedOpenIsNotRetriedAtOnce(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("os.Chmod cannot make a folder unwritable on Windows: it sets the read-only attribute, which folders ignore")
	}
	if os.Getuid() == 0 {
		t.Skip("permissions do not apply to root")
	}
	now := time.Unix(1_000_000, 0)
	s := openStore(t, func(o *Options) { o.Now = func() time.Time { return now } })
	if err := os.Chmod(s.Root(), 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(s.Root(), 0o700)
	for range 3 {
		if _, _, err := s.Append(ref, &Entry{Tool: "open"}); err == nil {
			t.Fatal("appended into a folder that cannot be written")
		}
	}
	_ = os.Chmod(s.Root(), 0o700)
	if _, _, err := s.Append(ref, &Entry{Tool: "open"}); action.CodeOf(err) != CodeUnavailable {
		t.Fatalf("retried at once: %v", err)
	}
	now = now.Add(2 * openRetry)
	if _, _, err := s.Append(ref, &Entry{Tool: "open"}); err != nil {
		t.Fatalf("not retried later: %v", err)
	}
	ents, _ := os.ReadDir(s.Root())
	if len(ents) != 1 || ents[0].Name() != ref.ID {
		t.Errorf("directories: %v", ents)
	}
}

// Temporary export files left behind are removed once they are old.
func TestSweepRemovesStaleExports(t *testing.T) {
	s := openStore(t, nil)
	old, fresh := filepath.Join(s.Root(), ".export-1.zip"), filepath.Join(s.Root(), ".export-2.zip")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * staleExport)
	_ = os.Chtimes(old, past, past)
	s.Sweep()
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Error("a stale export file was kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("an export in progress was removed")
	}
}

// Saving the network log does not hold up the log while the HAR is written.
func TestSaveNetworkDoesNotBlockEntries(t *testing.T) {
	s := openStore(t, nil)
	if _, _, err := s.Append(ref, &Entry{Tool: "open"}); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.SaveNetwork(ref.ID, func(w io.Writer) error {
			<-release
			_, err := io.WriteString(w, `{"log":{}}`)
			return err
		})
	}()
	appended := make(chan error, 1)
	go func() {
		_, _, err := s.Append(ref, &Entry{Tool: "click"})
		if err == nil {
			_, err = s.Read(ref.ID, Query{})
		}
		appended <- err
	}()
	select {
	case err := <-appended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an entry waited for the network log to be written")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	man, err := s.Export(context.Background(), ref.ID, &nopWriter{&buf}, ExportOptions{})
	if err != nil || man.Files["network.har"] == 0 {
		t.Fatalf("export after save: %+v %v", man, err)
	}
}

type nopWriter struct{ b *strings.Builder }

func (w *nopWriter) Write(p []byte) (int, error) { return w.b.Write(p) }

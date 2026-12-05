package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/record"
)

type passMasker struct{}

func (passMasker) MaskString(s string) string { return s }
func (passMasker) MaskBytes(b []byte) []byte  { return b }

// Without the service the trace commands read the recordings on disk.
func TestTraceOffline(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.HomeEnv, home)
	st, err := record.Open(record.Options{Root: filepath.Join(home, "recordings"), Masker: passMasker{}})
	if err != nil {
		t.Fatal(err)
	}
	ref := record.SessionRef{ID: "s_abc234", Name: "work"}
	for _, tool := range []string{"open", "click"} {
		if _, _, err := st.Append(ref, &record.Entry{Tool: tool, OK: true, URLAfter: "https://app.test/"}); err != nil {
			t.Fatal(err)
		}
	}
	st.End(ref.ID)
	st.Close()

	var out, errb bytes.Buffer
	if code := run([]string{"trace", "list"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "s_abc234") || !strings.Contains(out.String(), "2 entries") {
		t.Fatalf("list: %d %q %q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run([]string{"trace", "log", "work", "--last", "1"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "a_000002") || strings.Contains(out.String(), "a_000001") {
		t.Fatalf("log: %d %q %q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run([]string{"trace", "log", "work", "--json"}, &out, &errb); code != 0 || strings.Count(out.String(), "\n") != 2 {
		t.Fatalf("log json: %d %q", code, out.String())
	}
	var e record.Entry
	if err := json.Unmarshal([]byte(strings.SplitN(out.String(), "\n", 2)[0]), &e); err != nil || e.Tool != "open" {
		t.Fatalf("entry %+v %v", e, err)
	}
	dest := filepath.Join(t.TempDir(), "run.reyatrace.zip")
	out.Reset()
	if code := run([]string{"trace", "export", "work", "--out", dest}, &out, &errb); code != 0 || !strings.Contains(out.String(), "2 actions") {
		t.Fatalf("export: %d %q %q", code, out.String(), errb.String())
	}
	zr, err := zip.OpenReader(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names["actions.jsonl"] || !names["manifest.json"] {
		t.Fatalf("archive %v", names)
	}
	// An existing file is not overwritten.
	errb.Reset()
	if code := run([]string{"trace", "export", "work", "--out", dest}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "EXPORT_PATH_DENIED") && !strings.Contains(errb.String(), "exists") {
		t.Fatalf("overwrite: %d %q", code, errb.String())
	}
	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{"trace", "log"}, 2},
		{[]string{"trace", "nope"}, 2},
		{[]string{"trace", "list", "x"}, 2},
		{[]string{"trace", "log", "nobody"}, 1},
		{[]string{"trace", "export", "work", "--out", "x.tar"}, 2},
		{[]string{"trace"}, 0},
	} {
		if code := run(c.args, &out, &errb); code != c.code {
			t.Errorf("%v: %d, want %d", c.args, code, c.code)
		}
	}
}

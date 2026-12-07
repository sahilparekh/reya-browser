package record

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// TraceFormat names the trace archive format in its manifest.
const TraceFormat = "reya-trace"

// TraceExt is the file extension of a trace archive.
const TraceExt = ".reyatrace.zip"

// ExportOptions configure a trace export.
type ExportOptions struct {
	// Network writes the session's network log as HAR (masked by the network layer) and
	// returns how many requests it holds. Nil uses the network.har saved when the session
	// ended, if there is one.
	Network func(ctx context.Context, w io.Writer) (int, error)
	// Events writes the session's events as JSON lines and returns how many. Nil leaves them
	// out.
	Events func(ctx context.Context, w io.Writer) (int, error)
	// NoThumbs leaves the screenshots out; NoDOM leaves the DOM recording out.
	NoThumbs bool
	NoDOM    bool
	// MaxBytes fails the export with TRACE_TOO_LARGE past this many bytes; 0 means 1 GiB.
	MaxBytes int64
	// Version is the program version written into the manifest.
	Version string
	// Fresh, if set, is asked about each action's stamp (Entry.Stamp): an action it does not
	// call fresh is left out of the archive, whatever it holds, and one note says how many
	// were. An agent's export sets it.
	Fresh func(stamp uint64) bool
}

// Manifest is manifest.json of a trace archive.
type Manifest struct {
	Format      string           `json:"format"`
	Version     int              `json:"version"`
	Session     string           `json:"session"`
	Name        string           `json:"name,omitempty"`
	Created     time.Time        `json:"created"`
	Started     time.Time        `json:"started"`
	Ended       *time.Time       `json:"ended,omitempty"`
	Masked      bool             `json:"masked"`
	ReyaBrowser string           `json:"reya_browser,omitempty"`
	Files       map[string]int64 `json:"files"`
	Contents    Contents         `json:"contents"`
	Notes       []string         `json:"notes,omitempty"`
}

// Contents counts what a trace holds.
type Contents struct {
	Actions int `json:"actions"`
	Thumbs  int `json:"thumbs"`
	Network int `json:"network"`
	Events  int `json:"events"`
	// DOMTabs and DOMEvents count the DOM recording: one dom/<tab>.jsonl per tab, one rrweb
	// event per line.
	DOMTabs   int `json:"dom_tabs,omitempty"`
	DOMEvents int `json:"dom_events,omitempty"`
}

// errTooLarge stops a write that went past the limit.
var errTooLarge = errors.New("trace too large")

type limitWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n+int64(len(p)) > l.limit {
		return 0, errTooLarge
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return n, err
}

// Export writes the trace archive of a recording (an id or a name) to w. Everything in it was
// masked when it was stored, and the action log, the DOM recording and a saved network log are
// masked again with the store's masker (when it has one); a live network log and the events are
// masked by the layers that write them.
func (s *Store) Export(ctx context.Context, ref string, w io.Writer, o ExportOptions) (Manifest, error) {
	m, ok := s.Find(ref)
	if !ok {
		return Manifest{}, action.New(CodeUnavailable, fmt.Sprintf("there is no recording of session %q", ref),
			"Check the session name; recordings are kept for record.retention_days.")
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = 1 << 30
	}
	lw := &limitWriter{w: w, limit: o.MaxBytes}
	zw := zip.NewWriter(lw)
	man := Manifest{Format: TraceFormat, Version: Version, Session: m.Session, Name: m.Name, Created: s.o.Now().UTC(),
		Started: m.Created, Ended: m.Ended, Masked: true, ReyaBrowser: o.Version, Files: map[string]int64{}}
	fail := func(err error) (Manifest, error) {
		_ = zw.Close()
		if errors.Is(err, errTooLarge) {
			return Manifest{}, action.New(CodeTraceTooLarge, fmt.Sprintf("the trace grew past %d MiB", o.MaxBytes>>20),
				"Export without screenshots, or ask the user to raise record.export_max_mb.")
		}
		if ctx.Err() != nil {
			return Manifest{}, action.Cancelled()
		}
		var ae *action.Error
		if errors.As(err, &ae) {
			return Manifest{}, ae
		}
		return Manifest{}, action.Wrap(err, CodeExportFailed, "the trace could not be written", "Retry; check free disk space.")
	}
	add := func(name string, fn func(io.Writer) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: man.Created})
		if err != nil {
			return err
		}
		cw := &countWriter{w: fw}
		if err := fn(cw); err != nil {
			return err
		}
		man.Files[name] = cw.n
		return nil
	}

	// The action log, in order, as one file.
	stale := 0
	if err := add("actions.jsonl", func(w io.Writer) error {
		files := s.openParts(m.Dir)
		defer func() {
			for _, f := range files {
				_ = f.Close()
			}
		}()
		for _, f := range files {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64<<10), maxLineBytes+1)
			for sc.Scan() {
				// Masked again: a value the masker learned since the line was written is hidden.
				line := s.remask(sc.Bytes())
				if line == nil {
					continue
				}
				if o.Fresh != nil {
					var h struct {
						Seq int64 `json:"seq"`
					}
					// Asked after the line was masked (package epoch).
					if json.Unmarshal(sc.Bytes(), &h) != nil || !o.Fresh(s.stampsOf(m.Session, []int64{h.Seq})[0]) {
						stale++
						continue
					}
				}
				man.Contents.Actions++
				if _, err := w.Write(append(line, '\n')); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return fail(err)
	}
	if stale > 0 {
		man.Notes = append(man.Notes, fmt.Sprintf("%d earlier actions left out: logged before a secret was added, changed or provided, they are no longer available to agents", stale))
	}

	if !o.NoThumbs {
		thumbs, _ := filepath.Glob(filepath.Join(m.Dir, "thumbs", "*.jpg"))
		for _, t := range thumbs {
			name := "thumbs/" + filepath.Base(t)
			if err := add(name, func(w io.Writer) error {
				f, err := os.Open(t)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = io.Copy(w, f)
				return err
			}); err != nil {
				return fail(err)
			}
			man.Contents.Thumbs++
		}
	} else {
		man.Notes = append(man.Notes, "screenshots left out on request")
	}

	switch {
	case o.Network != nil:
		if err := add("network.har", func(w io.Writer) error {
			n, err := o.Network(ctx, w)
			man.Contents.Network = n
			return err
		}); err != nil {
			return fail(err)
		}
	default:
		saved := filepath.Join(m.Dir, "network.har")
		if _, err := os.Stat(saved); err == nil {
			if err := add("network.har", func(w io.Writer) error {
				b, err := os.ReadFile(saved)
				if err != nil {
					return err
				}
				// Masked again, like the action log; a log the masker leaves unreadable is left out.
				if s.o.Masker != nil {
					if !s.maskerReady() {
						b = nil
					} else if b = s.o.Masker.MaskBytes(b); !json.Valid(b) {
						b = nil
					}
					if b == nil {
						b = []byte(`{"_omitted":"the saved network log could not be checked for secret values"}`)
					}
				}
				_, err = w.Write(b)
				man.Contents.Network = -1 // not counted for a saved log
				return err
			}); err != nil {
				return fail(err)
			}
			man.Notes = append(man.Notes, "network log as saved when the session ended (headers and timings; no bodies unless record.keep_network = bodies)")
		} else {
			man.Notes = append(man.Notes, "no network log: the session ended without one being saved")
		}
	}

	if !o.NoDOM {
		// Masked again, line by line, like the action log.
		tabs, n, err := s.exportDOM(m.Dir, add)
		if err != nil {
			return fail(err)
		}
		man.Contents.DOMTabs, man.Contents.DOMEvents = tabs, n
	} else {
		man.Notes = append(man.Notes, "DOM recording left out on request")
	}

	if o.Events != nil {
		if err := add("events.jsonl", func(w io.Writer) error {
			n, err := o.Events(ctx, w)
			man.Contents.Events = n
			return err
		}); err != nil {
			return fail(err)
		}
	}

	if err := add("manifest.json", func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(man)
	}); err != nil {
		return fail(err)
	}
	if err := zw.Close(); err != nil {
		return fail(err)
	}
	return man, nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// ExportFile writes the trace archive to path, which must not exist and whose folder must. The
// file is written beside its final name and renamed into place only when complete, mode 0600.
func (s *Store) ExportFile(ctx context.Context, ref, path string, o ExportOptions) (Manifest, int64, error) {
	if !strings.HasSuffix(path, ".zip") {
		return Manifest{}, 0, action.New(CodeExportPathDenied, "the trace file name must end in .zip", "Use a name such as run"+TraceExt+".")
	}
	dir := filepath.Dir(path)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return Manifest{}, 0, action.New(CodeExportPathDenied, "the folder for the trace does not exist", "Create it first, or pick another path.")
	}
	if _, err := os.Lstat(path); err == nil {
		return Manifest{}, 0, action.New(CodeExportPathDenied, "a file already exists at that path; it is not overwritten", "Pick another file name.")
	}
	tmp, err := os.CreateTemp(dir, ".reyatrace-*.tmp")
	if err != nil {
		return Manifest{}, 0, action.Wrap(err, CodeExportPathDenied, "the trace cannot be written in that folder", "Pick a folder you can write to.")
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return Manifest{}, 0, action.Wrap(err, CodeExportFailed, "the trace could not be written", "")
	}
	bw := bufio.NewWriterSize(tmp, 256<<10)
	man, err := s.Export(ctx, ref, bw, o)
	if err == nil {
		err = bw.Flush()
	}
	if err == nil {
		err = tmp.Sync()
	}
	fi, _ := tmp.Stat()
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		var ae *action.Error
		if errors.As(err, &ae) {
			return Manifest{}, 0, ae
		}
		return Manifest{}, 0, action.Wrap(err, CodeExportFailed, "the trace could not be written", "Retry; check free disk space.")
	}
	// Link, not rename: a file that appeared meanwhile is never replaced.
	if err := os.Link(name, path); err != nil {
		return Manifest{}, 0, action.Wrap(err, CodeExportPathDenied, "the trace could not be put in place", "Pick another file name.")
	}
	var size int64
	if fi != nil {
		size = fi.Size()
	}
	return man, size, nil
}

// SafeName turns a session name into the start of a file name: letters, digits, '-' and '_'
// kept, anything else replaced with '_', at most 60 characters.
func SafeName(v string) string {
	var b strings.Builder
	for _, r := range v {
		if b.Len() >= 60 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

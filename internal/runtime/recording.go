package runtime

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/record/replay"
)

// RecordingsDir is where the action logs live.
func RecordingsDir(d config.Dirs) string { return filepath.Join(d.Data, "recordings") }

// ReplaysDir is the operator's library of replay scripts.
func ReplaysDir(d config.Dirs) string { return filepath.Join(d.Data, "replays") }

// Replays returns the operator's library of replay scripts. Agents may run the scripts in it;
// only the operator (CLI, operator API) writes to it.
func (s *Service) Replays() replay.Library { return replay.Library{Root: ReplaysDir(s.o.Dirs)} }

// recMasker is the agent channel's masker, as the recording uses it: every stored string goes
// through MaskClipped (whole values, in every spelling masking knows), and every stored
// line through MaskBytes once more. The passwords agents typed as plain text are hidden after
// that (plainpass.go).
type recMasker struct{ s *Service }

func (m recMasker) MaskString(v string) string {
	return m.s.passwords.table.Load().MaskString(m.s.MaskClipped(v))
}
func (m recMasker) MaskBytes(b []byte) []byte {
	return m.s.passwords.table.Load().MaskBytes(m.s.MaskBytes(b))
}

// Ready reports whether the masker's secret sources are still open: once the service starts
// closing them, the store withholds what it would write or read back.
func (m recMasker) Ready() bool { return !m.s.rec.closed.Load() }

// recState holds the action log store; st is nil when the log is off. closed is set when the
// store is closed, before the masker's sources (host secrets, vault) are.
type recState struct {
	st     *record.Store
	closed atomic.Bool
}

// openRecordings opens the action log store. A store that cannot be opened turns the log off
// for this process; sessions run as usual.
func (s *Service) openRecordings() {
	c := s.cfg.Record
	st, err := record.Open(record.Options{
		Root:            RecordingsDir(s.o.Dirs),
		Masker:          recMasker{s},
		Bus:             s.bus,
		Retention:       time.Duration(c.RetentionDays) * 24 * time.Hour,
		MaxSessionBytes: int64(c.MaxSessionMB) << 20,
		DOMRate:         int64(c.DOMRateKB) << 10,
		DOMMaxBytes:     int64(c.DOMMaxMB) << 20,
		Logger:          s.log,
	})
	if err != nil {
		s.log.Warn("the action log is off: its folder cannot be used", "err", err)
		return
	}
	s.rec.st = st
}

// Recordings returns the action log store, or nil when it could not be opened.
func (s *Service) Recordings() *record.Store { return s.rec.st }

// RecordConfig returns the record settings.
func (s *Service) RecordConfig() config.Record { return s.cfg.Record }

// Recording reports whether commands are logged in this process.
func (s *Service) Recording() bool { return s.rec.st != nil && s.cfg.Record.Enabled }

// endRecording saves a session's network log beside its recording (record.keep_network) and
// closes the recording. Sessions that logged nothing get nothing.
func (s *Service) endRecording(rt *Session) {
	st := s.rec.st
	if st == nil || rt == nil || !st.Has(rt.id) {
		return
	}
	if mode := s.cfg.Record.KeepNetwork; mode != "off" && mode != "" {
		bodies := network.HARBodiesNone
		if mode == "bodies" {
			bodies = network.HARBodiesText
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := st.SaveNetwork(rt.id, func(w io.Writer) error {
			_, err := rt.writeHAR(ctx, w, bodies)
			return err
		})
		cancel()
		if err != nil {
			s.log.Warn("the session's network log could not be saved with its recording", "session", rt.id, "err", err)
		}
	}
	st.End(rt.id)
}

// endRecordingIfCurrent ends the recording of a session that ended, from the runtime that was
// its current one (a runtime a restart replaced has nothing to save).
func (s *Service) endRecordingIfCurrent(id string, rt *Session) {
	s.mu.Lock()
	current := s.sessions[id] == rt
	s.mu.Unlock()
	if current {
		s.endRecording(rt)
	}
}

// endRecordings ends the recordings of the sessions a shutdown is about to close, while their
// network logs can still be read.
func (s *Service) endRecordings(rts []*Session) {
	for _, rt := range rts {
		s.endRecording(rt)
	}
}

// closeRecordings closes the store.
func (s *Service) closeRecordings() {
	if s.rec.st != nil {
		s.rec.st.Close()
	}
	s.rec.closed.Store(true)
}

// writeHAR writes the session's whole network log as HAR, masked and redacted as an export.
func (rt *Session) writeHAR(ctx context.Context, w io.Writer, bodies string) (int, error) {
	flt, err := network.ParseQuery(network.Query{Scope: network.ScopeSession, Tab: "all", Type: "all"}, time.Now())
	if err != nil {
		return 0, err
	}
	res, err := rt.Recorder.WriteHAR(ctx, w, flt, network.HAROptions{Bodies: bodies, Version: rt.svc.o.Version, MaskJSON: rt.svc.maskPasswords})
	return res.Entries, err
}

// TraceOptions returns what a trace export of session id needs: the live network log when the
// session still runs in this process (with text bodies when bodies is set), its events, the size
// limit and the version.
func (s *Service) TraceOptions(id string, bodies bool) record.ExportOptions {
	o := record.ExportOptions{MaxBytes: int64(s.cfg.Record.ExportMaxMB) << 20, Version: s.o.Version}
	if rt := s.runtimeOf(id); rt != nil {
		mode := network.HARBodiesNone
		if bodies {
			mode = network.HARBodiesText
		}
		o.Network = func(ctx context.Context, w io.Writer) (int, error) { return rt.writeHAR(ctx, w, mode) }
	}
	o.Events = func(_ context.Context, w io.Writer) (int, error) { return s.writeEvents(id, w) }
	return o
}

// maxTraceEvents bounds the events of one trace.
const maxTraceEvents = 100_000

// writeEvents writes the session's retained events (not the action log's own, nothing captured
// under a private pause, and nothing captured before the service learned a value it hides) as
// JSON lines, masked once more.
func (s *Service) writeEvents(id string, w io.Writer) (int, error) {
	f := events.Filter{Session: id, Exclude: []string{record.EventActionDone}}
	var since uint64
	n := 0
	for n < maxTraceEvents {
		pg := s.bus.Read(f, since, events.MaxReadLimit)
		for _, e := range pg.Events {
			e.Data = s.maskPasswords(s.MaskBytes(e.Data))
			b, err := json.Marshal(e)
			if err != nil || !s.known.Fresh(e.Stamp) { // looked at after the mask (package epoch)
				continue
			}
			if _, err := w.Write(append(b, '\n')); err != nil {
				return n, err
			}
			n++
		}
		if !pg.More || pg.Next <= since {
			break
		}
		since = pg.Next
	}
	return n, nil
}

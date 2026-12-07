package runtime

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Names and settings an agent gave.
//
// A value is labelled where its text comes from one of the secret's own sites (strike.go).
// Some of what the service shows comes from no site at all: it is what an agent gave it. The
// name of a session or a profile, the name a client calls itself, the reason of a pause, a
// proxy or a folder, the sites an agent's script ran on. The arguments of a call are judged
// when the call is made, and a call that holds a value is refused. But a name given before a
// value was known was judged without it, and the service repeats it afterwards in every
// list: a label in it would say which of the names an agent chose in advance is the value.
//
// So the service keeps the texts agents gave it that its lists repeat (Wrote). Whenever the
// set of values it hides has changed, and whenever a text is added, each text is judged like
// the arguments of a call. One that holds the whole value of a stored secret is a strike
// against the secret, recorded once for that text and that secret, and is from then on shown
// as "[withheld]" wherever it stands, in every spelling masking knows, under no secret's
// name. A text that holds no value is shown as ever: nothing tells the two apart without the
// strike. The judging is done before the next text is masked, so no output shows a label
// inside such a text first.
//
// A profile outlives the service. The strikes recorded for what a profile is listed with are
// kept by profile and secret (writtenFile, names only): a later run withholds the text again
// and records nothing more, so a name cannot be made to count against a secret each time the
// service starts.

// writtenFile keeps, by profile, the secrets a strike was recorded for because of what the
// profile is listed with. It holds names of profiles and of secrets, never a value.
const writtenFile = "secret-names.json"

// maxWritten bounds the texts kept. Past it texts that hold no value are dropped; they are
// kept again when a result is about to repeat them.
const maxWritten = 16384

type writtenSet struct {
	// stale is set when a text was added since the texts were last judged, and at is the
	// clock's count they were last judged at: read without the lock, on every mask.
	stale atomic.Bool
	at    atomic.Uint64

	mu sync.Mutex
	// texts are the texts kept, each with the profile it is listed with ("" for none).
	texts map[string]string
	// counted is, by text or by profile, the secrets a strike was recorded for.
	counted map[string]map[string]bool
	// held are the texts shown as withheld, and table masks them.
	held   map[string]bool
	table  atomic.Pointer[vault.MaskTable]
	loaded bool
}

type writtenDoc struct {
	Version  int                 `json:"version"`
	Profiles map[string][]string `json:"profiles"`
}

func writtenScope(text, profile string) string {
	if profile != "" {
		return "p:" + profile
	}
	return "t:" + text
}

// Wrote records texts an agent gave the service that its lists repeat: a session's name, a
// client's, the reason of a pause, a setting. They are judged before the next output is
// masked (see the top of this file). Recording a text again changes nothing.
func (s *Service) Wrote(texts ...string) { s.wrote("", texts) }

// WroteProfile is Wrote for what the profile named profile is listed with (its name, its
// notes, its proxy, the sites it keeps): a strike for it is recorded once for the profile,
// in every run of the service.
func (s *Service) WroteProfile(profile string, texts ...string) { s.wrote(profile, texts) }

func (s *Service) wrote(profile string, texts []string) {
	w := &s.written
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, t := range texts {
		if len(t) < 4 { // too short to hold a value masking looks for
			continue
		}
		if p, ok := w.texts[t]; ok && (p != "" || profile == "") {
			continue
		}
		if w.texts == nil {
			w.texts = map[string]string{}
		}
		if len(w.texts) >= maxWritten {
			for old := range w.texts {
				if !w.held[old] {
					delete(w.texts, old)
				}
				if len(w.texts) < maxWritten/2 {
					break
				}
			}
		}
		w.texts[t] = profile
		w.stale.Store(true)
	}
}

// judgeWritten judges the texts kept when the set of values has changed or a text was added
// since they were last judged. It is called before every mask, so it returns at once when
// there is nothing to do.
func (s *Service) judgeWritten() {
	w := &s.written
	now := s.known.Now()
	if !w.stale.Load() && w.at.Load() == now {
		return
	}
	if s.secrets == nil {
		return
	}
	w.mu.Lock()
	if !w.stale.Load() && w.at.Load() == now {
		w.mu.Unlock()
		return
	}
	w.loadLocked(s)
	w.stale.Store(false)
	var strikes []string
	grew, kept := false, false
	for text, profile := range w.texts {
		sn := s.strictSeen([]byte(text))
		if len(sn.names) == 0 {
			continue
		}
		if !w.held[text] {
			if w.held == nil {
				w.held = map[string]bool{}
			}
			w.held[text] = true
			grew = true
		}
		sc := writtenScope(text, profile)
		for _, n := range sn.names {
			if w.counted[sc][n] {
				continue
			}
			if w.counted == nil {
				w.counted = map[string]map[string]bool{}
			}
			if w.counted[sc] == nil {
				w.counted[sc] = map[string]bool{}
			}
			w.counted[sc][n] = true
			kept = kept || profile != ""
			if !slices.Contains(strikes, n) {
				strikes = append(strikes, n)
			}
		}
	}
	if grew {
		es := make([]vault.MaskEntry, 0, len(w.held))
		for text := range w.held {
			es = append(es, vault.MaskEntry{Name: "withheld", Value: []byte(text)})
		}
		sort.Slice(es, func(i, j int) bool { return string(es[i].Value) < string(es[j].Value) })
		// The texts are shown as withheld from here on; the strike is recorded just below,
		// before the output that made this happen is returned.
		w.table.Store(vault.NewMaskTable(es))
	}
	if kept {
		w.saveLocked(s)
	}
	w.at.Store(now)
	w.mu.Unlock()
	if len(strikes) > 0 {
		sort.Strings(strikes)
		s.strike("", "", strikeWritten, strikes)
	}
}

// loadLocked reads the strikes recorded for profiles in earlier runs, once. Profiles that are
// gone are left out.
func (w *writtenSet) loadLocked(s *Service) {
	if w.loaded {
		return
	}
	w.loaded = true
	if s.o.Dirs.Data == "" {
		return
	}
	b, err := os.ReadFile(filepath.Join(s.o.Dirs.Data, writtenFile))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.Warn("the strikes recorded for profile names could not be read", "err", err)
		}
		return
	}
	var d writtenDoc
	if err := json.Unmarshal(b, &d); err != nil {
		s.log.Warn("the strikes recorded for profile names could not be read", "err", err)
		return
	}
	var live map[string]bool
	if s.profiles != nil {
		if ps, err := s.profiles.List(); err == nil {
			live = map[string]bool{}
			for _, p := range ps {
				live[p.Name] = true
			}
		}
	}
	for p, names := range d.Profiles {
		if live != nil && !live[p] {
			continue
		}
		for _, n := range names {
			if w.counted == nil {
				w.counted = map[string]map[string]bool{}
			}
			if w.counted["p:"+p] == nil {
				w.counted["p:"+p] = map[string]bool{}
			}
			w.counted["p:"+p][n] = true
		}
	}
}

// saveLocked writes the strikes recorded for profiles.
func (w *writtenSet) saveLocked(s *Service) {
	dir := s.o.Dirs.Data
	if dir == "" {
		return
	}
	d := writtenDoc{Version: 1, Profiles: map[string][]string{}}
	for sc, names := range w.counted {
		if len(sc) < 3 || sc[:2] != "p:" {
			continue
		}
		for n := range names {
			d.Profiles[sc[2:]] = append(d.Profiles[sc[2:]], n)
		}
		sort.Strings(d.Profiles[sc[2:]])
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err == nil {
		var tmp *os.File
		if tmp, err = os.CreateTemp(dir, writtenFile+".*"); err == nil {
			_, err = tmp.Write(append(b, '\n'))
			if err == nil {
				err = tmp.Chmod(0o600)
			}
			if cerr := tmp.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = os.Rename(tmp.Name(), filepath.Join(dir, writtenFile))
			}
			if err != nil {
				_ = os.Remove(tmp.Name())
			}
		}
	}
	if err != nil {
		s.log.Warn("the strikes recorded for profile names could not be written; a later run may count them again", "err", err)
	}
}

// withheld returns b with every text an agent gave that holds a stored value replaced by
// withheldText (see the top of this file), b itself when there is none.
func (s *Service) withheld(b []byte) []byte {
	s.judgeWritten()
	t := s.written.table.Load()
	if t == nil || t.Len() == 0 || len(b) == 0 {
		return b
	}
	_, hits := t.Mask(b)
	if len(hits) == 0 {
		return b
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Start < hits[j].Start })
	out := make([]byte, 0, len(b))
	cur := 0
	for _, h := range hits {
		if h.Start < 0 || h.End > len(b) || h.Start >= h.End {
			continue
		}
		if h.Start >= cur {
			out = append(out, b[cur:h.Start]...)
			out = append(out, withheldText...)
		}
		cur = max(cur, h.End)
	}
	return append(out, b[cur:]...)
}

func (s *Service) withheldString(text string) string {
	s.judgeWritten()
	if t := s.written.table.Load(); t == nil || t.Len() == 0 || text == "" {
		return text
	}
	return string(s.withheld([]byte(text)))
}

// DropWritten returns raw, an encoded result, with the texts agents gave that hold a stored
// value replaced as every output shows them: what is left is what the result holds of pages.
func (s *Service) DropWritten(raw []byte) []byte { return s.withheld(raw) }

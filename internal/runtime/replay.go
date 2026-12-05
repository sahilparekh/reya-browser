package runtime

import (
	"bytes"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/record/replay"
)

// maxReplayLog bounds the action log read for one save.
const maxReplayLog = 50_000

// SaveReplay makes a replay script from part of a session's action log (o says which part and
// which values become parameters) and writes it to lib. The session id, the masker, the step
// limit and the creation details are set here. Without replace an existing script is left as it
// is (REPLAY_EXISTS).
func (s *Service) SaveReplay(id string, o replay.SaveOptions, lib replay.Library, replace bool) (*replay.Saved, string, []byte, error) {
	st := s.rec.st
	if st == nil {
		return nil, "", nil, action.New(record.CodeUnavailable, "the action log is off",
			"Set record.enabled = true; scripts are made from the action log.")
	}
	if err := replay.CheckName(o.Name); err != nil {
		return nil, "", nil, err
	}
	entries, err := readReplayLog(st, id)
	if err != nil {
		return nil, "", nil, err
	}
	o.Session, o.Mask, o.MaxSteps = id, s.MaskClipped, s.cfg.Record.ReplayMaxSteps
	o.By, o.Now = "reya-browser "+s.Version(), time.Now()
	saved, err := replay.Convert(entries, o)
	if err != nil {
		return nil, "", nil, err
	}
	b, err := s.ReplayBytes(saved.Script)
	if err != nil {
		return nil, "", nil, err
	}
	path, err := writeReplay(lib, o.Name, b, replace)
	if err != nil {
		return nil, "", nil, err
	}
	return saved, path, b, nil
}

// ImportReplay checks a script file strictly (format, tools, arguments, locators, the step
// limit, the name it gives itself) and stores it in the library under name. The masker must
// leave every byte of it as it is.
func (s *Service) ImportReplay(name string, b []byte, replace bool) (*replay.Script, string, error) {
	if err := replay.CheckName(name); err != nil {
		return nil, "", err
	}
	sc, err := replay.Parse(b, s.cfg.Record.ReplayMaxSteps)
	if err != nil {
		return nil, "", err
	}
	if sc.Name != name {
		return nil, "", action.New(replay.CodeInvalid, "the script calls itself "+sc.Name+", not "+name,
			"Store it under its own name, or change the name field in the file.")
	}
	if err := s.checkReplayText(b); err != nil {
		return nil, "", err
	}
	path, err := writeReplay(s.Replays(), name, b, replace)
	if err != nil {
		return nil, "", err
	}
	return sc, path, nil
}

// LoadReplay reads and checks a library script.
func (s *Service) LoadReplay(name string) (*replay.Script, []byte, error) {
	b, _, err := s.Replays().Read(name)
	if err != nil {
		return nil, nil, err
	}
	sc, err := replay.Parse(b, s.cfg.Record.ReplayMaxSteps)
	if err != nil {
		return nil, nil, err
	}
	if sc.Name != name {
		return nil, nil, action.New(replay.CodeInvalid, "the script file calls itself "+sc.Name, "Fix the name field, or store it under its own name.")
	}
	if err := s.checkReplayText(b); err != nil {
		return nil, nil, err
	}
	return sc, b, nil
}

// ReplayBytes encodes a script and checks that the masker leaves every byte of it as it is: a
// script never holds a value the masker would hide.
func (s *Service) ReplayBytes(sc *replay.Script) ([]byte, error) {
	b, err := sc.Encode()
	if err != nil {
		return nil, action.Wrap(err, replay.CodeInvalid, "the script could not be encoded", "")
	}
	if err := s.checkReplayText(b); err != nil {
		return nil, err
	}
	return b, nil
}

// CheckReplayText refuses a script file that holds anything the masker would hide: in its bytes
// as written, and in every string as decoded (keys included), so no escape spells a secret past
// the check.
func (s *Service) CheckReplayText(b []byte) error { return s.checkReplayText(b) }

func (s *Service) checkReplayText(b []byte) error {
	if !bytes.Equal(s.MaskBytes(b), b) {
		return errMasked()
	}
	return replay.CheckStrings(b, s.MaskClipped)
}

func errMasked() error {
	return action.New(replay.CodeInvalid, "the script holds a value the masker hides, so it was not used",
		"Type secrets as <secret>NAME</secret> and give secret parameters as placeholders.")
}

func writeReplay(lib replay.Library, name string, b []byte, replace bool) (string, error) {
	path, err := lib.Write(name, b, replace)
	if err != nil {
		if action.CodeOf(err) != "" {
			return "", err
		}
		return "", action.Wrap(err, replay.CodeInvalid, "the script could not be written", "Check the folder and free disk space.")
	}
	return path, nil
}

// readReplayLog reads a session's whole action log.
func readReplayLog(st *record.Store, id string) ([]record.Entry, error) {
	var out []record.Entry
	var after int64
	for {
		pg, err := st.Read(id, record.Query{After: after, Limit: 1000})
		if err != nil {
			if action.CodeOf(err) == record.CodeUnavailable {
				return nil, action.New(replay.CodeInvalid, "nothing has been logged in this session",
					"Do the task first with the action log on, then save it.")
			}
			return nil, err
		}
		out = append(out, pg.Entries...)
		if len(out) > maxReplayLog {
			return nil, action.New(replay.CodeInvalid, "the session's log is too long to make a script from",
				"Record the task in a session of its own.")
		}
		if !pg.More || pg.Next <= after {
			return out, nil
		}
		after = pg.Next
	}
}

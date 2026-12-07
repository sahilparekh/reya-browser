package runtime

import (
	"bytes"
	"context"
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
	saved, path, b, _, err := s.saveReplay(id, o, lib, replace, nil)
	return saved, path, b, err
}

// SaveAgentReplay is SaveReplay for an agent: the script is made only of the commands logged
// since the service last learned a value it hides, and is remembered as saved now, so that
// RunsAgentReplay can tell when it has gone stale. hidden is how many earlier commands were
// left out, whatever they held. An older command was judged without the value, and a script
// made of it would be checked against the value when it is saved and when it is run: what is
// refused there would answer a guess.
func (s *Service) SaveAgentReplay(ctx context.Context, id string, o replay.SaveOptions, lib replay.Library) (saved *replay.Saved, path string, b []byte, hidden int, err error) {
	stamp := s.known.From(ctx)
	saved, path, b, hidden, err = s.saveReplay(id, o, lib, false, s.known.Fresh)
	if err == nil {
		s.scripts.Store(path, stamp)
	}
	return saved, path, b, hidden, err
}

// AgentReplayFresh reports whether the script an agent saved at path was saved since the
// service last learned a value it hides. A file this process did not save there is not fresh.
func (s *Service) AgentReplayFresh(path string) bool {
	stamp, ok := s.scripts.Load(path)
	return ok && s.known.Fresh(stamp.(uint64))
}

func (s *Service) saveReplay(id string, o replay.SaveOptions, lib replay.Library, replace bool, fresh func(uint64) bool) (_ *replay.Saved, _ string, _ []byte, hidden int, _ error) {
	st := s.rec.st
	if st == nil {
		return nil, "", nil, 0, action.New(record.CodeUnavailable, "the action log is off",
			"Set record.enabled = true; scripts are made from the action log.")
	}
	if err := replay.CheckName(o.Name); err != nil {
		return nil, "", nil, 0, err
	}
	entries, hidden, err := readReplayLog(st, id, fresh)
	if err != nil {
		return nil, "", nil, hidden, err
	}
	o.Session, o.Mask, o.MaxSteps = id, s.MaskClipped, s.cfg.Record.ReplayMaxSteps
	o.By, o.Now = "reya-browser "+s.Version(), time.Now()
	saved, err := replay.Convert(entries, o)
	if err != nil {
		return nil, "", nil, hidden, err
	}
	b, err := s.ReplayBytes(saved.Script)
	if err != nil {
		return nil, "", nil, hidden, err
	}
	path, err := writeReplay(lib, o.Name, b, replace)
	if err != nil {
		return nil, "", nil, hidden, err
	}
	return saved, path, b, hidden, nil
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

// readReplayLog reads a session's whole action log. With fresh set, only the entries it calls
// fresh are read (record.Query.Fresh), and hidden counts the others.
func readReplayLog(st *record.Store, id string, fresh func(uint64) bool) (out []record.Entry, hidden int, err error) {
	var after int64
	for {
		pg, err := st.Read(id, record.Query{After: after, Limit: 1000, Fresh: fresh})
		if err != nil {
			if action.CodeOf(err) == record.CodeUnavailable {
				return nil, hidden, action.New(replay.CodeInvalid, "nothing has been logged in this session",
					"Do the task first with the action log on, then save it.")
			}
			return nil, hidden, err
		}
		hidden += pg.Hidden
		out = append(out, pg.Entries...)
		if len(out) > maxReplayLog {
			return nil, hidden, action.New(replay.CodeInvalid, "the session's log is too long to make a script from",
				"Record the task in a session of its own.")
		}
		if !pg.More || pg.Next <= after {
			return out, hidden, nil
		}
		after = pg.Next
	}
}

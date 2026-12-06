package supervisor

import (
	"context"

	"github.com/sahilparekh/reya-browser/internal/launcher"
)

// CloseAgain looks again at the browser of a supervisor whose Close could not confirm it gone
// (an incomplete close, or one that succeeded with its cleanup deferred because some of the
// browser's processes were still finishing their termination):
// the launcher's Close, called again, ends nothing new but checks once more (for up to its drain
// budget, or until ctx ends) whether every process has gone since, and then cleans up. When the
// browser is confirmed gone this time, the run record is removed (and an ephemeral profile the
// launcher made), and later Close and CloseAgain calls return the new report. Before Close has
// finished, it returns the zero report and false; after a close that confirmed the browser gone,
// that close's report.
func (s *Supervisor) CloseAgain(ctx context.Context) (launcher.CloseReport, bool, error) {
	s.mu.Lock()
	if s.state != StateClosed || s.closedRep == nil {
		s.mu.Unlock()
		return launcher.CloseReport{}, false, nil
	}
	rep, err, b := *s.closedRep, s.closedErr, s.last
	s.mu.Unlock()
	if rep.ConfirmedGone || b == nil {
		return rep, true, err
	}
	rep, err = b.Close(ctx, launcher.CloseOptions{Kill: true})
	if rep.ConfirmedGone {
		s.removeRecord()
		if b.RemovesUserDataDir() && !rep.RemovedUserDataDir {
			if gone, rerr := b.RemoveProfile(); rerr != nil {
				s.log.Warn("kept the ephemeral profile", "dir", b.UserDataDir(), "err", rerr)
			} else {
				rep.RemovedUserDataDir = gone
			}
		}
	}
	s.mu.Lock()
	s.closedRep, s.closedErr = &rep, err
	s.mu.Unlock()
	return rep, true, err
}

package supervisor

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// Prelaunched is a browser started ahead of the session that will run it (a
// warm pool's browser). It runs and has answered the start-up handshake, and
// its run record names the session id it will have, so an orphan sweep finds
// it like any session's browser. Nothing else has happened: no target is
// attached, no isolated world or hook exists, and no page has been touched.
// Adopt makes it a session's browser; Close ends it.
type Prelaunched struct {
	session string
	runDir  string
	b       *launcher.Browser
	policy  *cdp.Policy
	audit   *cdp.AuditLog
	log     *slog.Logger

	// notice is where the connection's notices go: nowhere until adopted.
	notice atomic.Pointer[func(cdp.Notice)]

	mu      sync.Mutex
	adopted bool
	closed  bool
}

// Prelaunch starts the browser of a future session: session is the id it
// will have (used for the run record and the logs). lo is used as it is,
// apart from its CDP options: the policy and audit log are kept (created as
// Start would when nil) and its notices are held back until Adopt.
func Prelaunch(ctx context.Context, session, runDir string, lo launcher.Options, log *slog.Logger) (*Prelaunched, error) {
	if session == "" {
		return nil, errors.New("supervisor: a session id is required")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	p := &Prelaunched{session: session, runDir: runDir, log: log.With("session", session),
		policy: lo.CDP.Policy, audit: lo.CDP.Audit}
	if p.policy == nil {
		p.policy = cdp.NewPolicy(cdp.ModeStandard)
	}
	if p.audit == nil {
		p.audit = cdp.NewAuditLog(0)
	}
	if lo.Session == "" {
		lo.Session = session
	}
	lo.CDP.Policy, lo.CDP.Audit = p.policy, p.audit
	lo.CDP.OnNotice = func(n cdp.Notice) {
		if f := p.notice.Load(); f != nil && *f != nil {
			(*f)(n)
		}
	}
	if lo.Logger == nil {
		lo.Logger = p.log
	}
	b, err := launcher.Launch(ctx, lo)
	if err != nil {
		return nil, err
	}
	p.b = b
	if dir := p.recordDir(); dir != "" {
		rec := proc.RunRecord{
			Session: session, PID: b.PID(), PGID: b.PID(), UserDataDir: b.UserDataDir(),
			Engine: b.Engine(), Exe: b.Path(), DaemonPID: os.Getpid(), StartedAt: b.StartedAt(), Owned: true,
		}
		if pi, err := proc.Info(b.PID()); err == nil {
			rec.ProcStart = pi.Start
		}
		if err := proc.WriteRunRecord(dir, rec); err != nil {
			p.log.Warn("could not write the run record", "err", err)
		}
	}
	return p, nil
}

func (p *Prelaunched) recordDir() string {
	if p.runDir == "" {
		return ""
	}
	return filepath.Join(p.runDir, proc.RunRecordSubdir)
}

// notices sends the connection's notices to f from now on.
func (p *Prelaunched) notices(f func(cdp.Notice)) { p.notice.Store(&f) }

// Browser returns the running browser.
func (p *Prelaunched) Browser() *launcher.Browser { return p.b }

// Alive reports whether the browser still runs and its debugging pipe is open.
func (p *Prelaunched) Alive() bool {
	select {
	case <-p.b.Done():
		return false
	case <-p.b.Conn().Done():
		return false
	default:
		return true
	}
}

// Ping asks the browser for its version (the supervisor's health check).
func (p *Prelaunched) Ping(ctx context.Context) error {
	_, err := cdproto.Call(ctx, p.b.Conn().Browser(), cdpbrowser.GetVersion, cdproto.Empty{})
	return err
}

// claim marks p adopted; it fails when p was adopted or closed already.
func (p *Prelaunched) claim() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.adopted || p.closed {
		return false
	}
	p.adopted = true
	return true
}

// Close ends a browser that was not adopted: Browser.close first unless kill,
// then the signals, then its profile (when the launch options remove it) and
// its run record once every process is confirmed gone. It does nothing
// after Adopt.
func (p *Prelaunched) Close(ctx context.Context, kill bool) (launcher.CloseReport, error) {
	p.mu.Lock()
	if p.adopted || p.closed {
		p.mu.Unlock()
		return launcher.CloseReport{}, nil
	}
	p.closed = true
	p.mu.Unlock()
	rep, err := p.b.Close(ctx, launcher.CloseOptions{Kill: kill, GraceTimeout: closeGrace(ctx)})
	if rep.ConfirmedGone {
		if dir := p.recordDir(); dir != "" {
			if rerr := proc.RemoveRunRecord(dir, p.session); rerr != nil {
				p.log.Warn("could not remove the run record", "err", rerr)
			}
		}
	}
	return rep, err
}

// closeGrace bounds the polite part of a close by ctx's deadline (the
// launcher's default otherwise).
func closeGrace(ctx context.Context) time.Duration {
	if d, ok := ctx.Deadline(); ok {
		if left := time.Until(d); left > 0 && left < launcher.DefaultCloseGrace {
			return left
		}
	}
	return 0
}

// Adopt supervises a prelaunched browser as Start supervises the one it
// launches: o.Launch must be the options p was started with (later restarts
// use them). The connection keeps p's call policy and audit log. Setup, the
// hooks and the target attach run now, as after any launch, so the session's
// pages see exactly what they would after Start. Adopt takes p over: on
// failure the browser has been ended (its profile is kept, as after a failed
// Start, for the caller to remove).
func Adopt(ctx context.Context, o Options, p *Prelaunched) (*Supervisor, error) {
	if p == nil || !p.claim() {
		return nil, errors.New("supervisor: the prelaunched browser was already adopted or closed")
	}
	if o.Session != p.session {
		p.kill()
		return nil, errors.New("supervisor: the prelaunched browser belongs to another session")
	}
	o.Launch.CDP.Policy, o.Launch.CDP.Audit = p.policy, p.audit
	s, err := startWith(ctx, o, p)
	if err != nil {
		// A failure before the launch step left the browser running.
		p.kill()
		return nil, err
	}
	return s, nil
}

// kill ends an adopted browser whose supervision did not start. It keeps the
// profile; the run record goes once the browser is confirmed gone.
func (p *Prelaunched) kill() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rep, _ := p.b.Close(ctx, launcher.CloseOptions{Kill: true, KeepUserDataDir: true})
	if rep.ConfirmedGone {
		if dir := p.recordDir(); dir != "" {
			_ = proc.RemoveRunRecord(dir, p.session)
		}
	}
}

package session

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

// ephemeralDir is a throwaway profile: <ephemeral root>/<session id>/ with a flocked .lock
// (so a sweep by another daemon leaves it alone) and the browser's user-data/.
type ephemeralDir struct {
	root string
	dir  string
	lock *profile.FileLock
}

func (e *ephemeralDir) userData() string { return filepath.Join(e.dir, profile.UserDataDir) }

func (e *ephemeralDir) unlock() { e.lock.Unlock() }

// remove deletes the directory (guarded: a plain directory directly inside the ephemeral
// root), then drops the lock.
func (e *ephemeralDir) remove(log *slog.Logger) {
	if err := profile.RemoveOwnedDir(e.dir, e.root); err != nil {
		log.Warn("kept a throwaway profile directory", "dir", e.dir, "err", err)
	}
	e.lock.Unlock()
}

// newEphemeralDir creates and locks the throwaway profile of session id.
func newEphemeralDir(root, id string) (*ephemeralDir, error) {
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, action.Wrap(err, CodeConfigInvalid, "cannot create the throwaway profile "+dir+": "+err.Error(),
			"Check the permissions and free space of Reya Browser's cache directory.")
	}
	lock, held, err := profile.TryLock(filepath.Join(dir, profile.LockFile))
	if err != nil || held {
		_ = profile.RemoveOwnedDir(dir, root)
		if err == nil {
			err = errors.New("its lock is held by another process")
		}
		return nil, action.Wrap(err, CodeConfigInvalid, "cannot lock the throwaway profile "+dir+": "+err.Error(), "Retry.")
	}
	e := &ephemeralDir{root: root, dir: dir, lock: lock}
	if err := os.Mkdir(e.userData(), 0o700); err != nil {
		e.remove(slog.New(slog.DiscardHandler))
		return nil, action.Wrap(err, CodeConfigInvalid, "cannot create the throwaway profile "+dir+": "+err.Error(),
			"Check the permissions and free space of Reya Browser's cache directory.")
	}
	return e, nil
}

// downloadDir decides and prepares the session's download directory. The default,
// <downloads root>/<session name>, is created; a directory given in the config must already
// exist inside the downloads root.
func (m *Manager) downloadDir(s *Session) (string, error) {
	root := m.o.DownloadsRoot
	if s.cfg.DownloadDir == "" {
		if root == "" {
			return "", nil
		}
		dir := filepath.Join(root, s.name)
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", action.Wrap(err, CodeConfigInvalid, "cannot create the download directory "+dir, "Check the permissions of the downloads directory.")
		}
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return "", action.New(CodeConfigInvalid, "refusing to use "+dir+" for downloads: it is not a plain directory",
				"Remove what is there, or set download_dir.")
		}
		return dir, nil
	}
	dir := s.cfg.DownloadDir
	refuse := func(why string) (string, error) {
		return "", action.New(CodeConfigInvalid, fmt.Sprintf("download directory %q %s", clip(dir, 200), why),
			"Give an existing directory inside the downloads directory, or leave download_dir out.")
	}
	if root == "" {
		return refuse("cannot be used: no downloads directory is configured")
	}
	if !filepath.IsAbs(dir) {
		return refuse("is not an absolute path")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return refuse("does not exist")
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return refuse("cannot be checked")
	}
	rel, err := filepath.Rel(realRoot, real)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return refuse("is not inside the downloads directory " + root)
	}
	if fi, err := os.Stat(real); err != nil || !fi.IsDir() {
		return refuse("is not a directory")
	}
	return real, nil
}

// Prep is what Options.Prepare gets for a launch.
type Prep struct {
	// Session is the session being started.
	Session *Session
	// Binding is the session's profile, held for the session; nil for a throwaway profile.
	Binding *profile.Binding
	// Binary is the browser binary being launched.
	Binary browser.Binary
	// Supervisor holds the launch options, which may be changed (environment, engine arguments,
	// window).
	Supervisor *supervisor.Options

	notices []Notice
	started []func()
}

// OnStarted queues f to run once the browser has started with this launch (not when the launch
// fails): for what must only change once the session really runs, such as the profile's own
// settings.
func (p *Prep) OnStarted(f func()) { p.started = append(p.started, f) }

// Notice queues a notice for the session's creator, delivered with the create's result.
func (p *Prep) Notice(typ, text string) {
	p.notices = append(p.notices, Notice{Type: typ, Session: p.Session.Name(), Text: text})
}

// runCleanup runs the cleanup Options.Prepare returned, once.
func (s *Session) runCleanup() {
	s.mu.Lock()
	f := s.cleanup
	s.cleanup = nil
	s.mu.Unlock()
	if f != nil {
		f()
	}
}

// takeLaunchNotices returns and clears the notices the launch queued.
func (s *Session) takeLaunchNotices() []Notice {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.launchNotices
	s.launchNotices = nil
	return n
}

// errClosedWhileStarting stops a launch whose session was closed; Create replaces it with the
// agent-facing error.
var errClosedWhileStarting = errors.New("the session was closed while it was starting")

// launch prepares the profile and starts the session's browser.
func (m *Manager) launch(ctx context.Context, s *Session) error {
	cfg := s.cfg
	dl, err := m.downloadDir(s)
	if err != nil {
		return err
	}

	engine := cfg.Engine
	var meta profile.Meta
	s.mu.Lock()
	b := s.binding
	s.mu.Unlock()
	if b != nil {
		if meta, err = b.Meta(); err != nil {
			return err
		}
		if engine == "" {
			engine = meta.Engine
		}
	}
	if engine == "" {
		engine = m.o.Defaults.Engine
	}
	if engine == "" {
		engine = browser.EngineChrome
	}
	bin, err := m.o.Resolve(ctx, engine)
	if err != nil {
		return err
	}

	lo := m.o.Launch
	lo.ExtraArgs = slices.Clone(lo.ExtraArgs)
	lo.EngineArgs = slices.Clone(lo.EngineArgs)
	lo.Env = slices.Clone(lo.Env)
	lo.Path, lo.Engine, lo.Session = bin.Path, engine, s.id
	lo.Headless = s.headless
	lo.ManagedRoots = m.roots()
	lo.EphemeralRoot = ""
	if v := cfg.Viewport; v != nil {
		lo.Window = browser.Size{Width: v.Width, Height: v.Height}
	}

	var eph *ephemeralDir
	if b != nil {
		if err := profile.CheckEngine(meta, engine, bin.Version, cfg.ForceEngine); err != nil {
			return err
		}
		if cfg.ForceEngine && meta.Engine != "" && meta.Engine != engine {
			m.log.Warn("a profile is being opened with another engine by force", "profile", b.Name(),
				"profile_engine", meta.Engine, "engine", engine, "session", s.id)
		}
		if _, err := b.Prepare(profile.PrepareOptions{DownloadDir: dl, Session: s.id}); err != nil {
			return err
		}
		lo.UserDataDir = b.UserDataDir()
		lo.RemoveUserDataDir = false
		lo.RealKeychain = meta.RealKeychain()
	} else {
		if eph, err = newEphemeralDir(m.o.EphemeralRoot, s.id); err != nil {
			return err
		}
		s.mu.Lock()
		s.ephemeral = eph
		s.mu.Unlock()
		if dl != "" {
			if err := profile.WriteDownloadPrefs(eph.userData(), dl); err != nil {
				return err
			}
		}
		lo.UserDataDir = eph.userData()
		lo.RemoveUserDataDir = true
		lo.RealKeychain = false
	}

	so := supervisor.Options{
		Session: s.id, Launch: lo, Restart: m.o.Restart, Bus: m.o.Bus, RunDir: m.o.RunDir, Logger: m.log,
	}
	if so.Restart == "" {
		so.Restart = supervisor.RestartNever
	}
	if m.o.Supervise != nil {
		m.o.Supervise(&so)
	}
	var started []func()
	if m.o.Prepare != nil {
		prep := &Prep{Session: s, Binding: b, Binary: bin, Supervisor: &so}
		cleanup, err := m.o.Prepare(ctx, prep)
		s.mu.Lock()
		s.cleanup = cleanup
		s.launchNotices = append(s.launchNotices, prep.notices...)
		s.mu.Unlock()
		started = prep.started
		if err != nil {
			return err
		}
	}
	// Last check before a browser exists: a close that came in meanwhile (Shutdown, KillProfile)
	// stops the launch here. From now on a close waits for Create, which tears down what it
	// started.
	s.mu.Lock()
	if s.closeStarted {
		s.mu.Unlock()
		return errClosedWhileStarting
	}
	s.inStart = true
	s.mu.Unlock()
	sup, err := supervisor.Start(ctx, so)
	if err != nil {
		return err
	}
	version := sup.Info().Version
	if b != nil {
		// The version known before the launch may have been a guess (or absent): check what
		// actually runs before the profile is marked as opened by it.
		if err := profile.CheckEngine(meta, engine, version, cfg.ForceEngine); err != nil {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.o.CloseTimeout)
			_, _ = sup.Close(cctx, true)
			cancel()
			return err
		}
		if err := b.RecordLaunch(engine, version, s.id); err != nil {
			m.log.Warn("could not record the launch in the profile's metadata", "profile", b.Name(), "err", err)
		}
	}
	s.mu.Lock()
	s.sup, s.engine, s.downloadDir = sup, engine, dl
	s.mu.Unlock()
	for _, f := range started {
		f()
	}
	return nil
}

// Package runtime composes the engine packages into a working browser service: a session manager
// whose every session gets its network capture, request router, console capture, tab tracker and
// page engines wired together, with the secrets vault expanding placeholders and masking every
// text that flows back to an agent.
//
// A [Service] is one process's engine. Tool adapters reach a session's browser through
// [Service.Use], which applies the session manager's lease rules and hands them a [Browser]: the
// running browser of that session with its tabs and pages.
package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cft"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth/geo"
	"github.com/sahilparekh/reya-browser/internal/stealth/pace"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Error codes owned by the runtime.
const (
	// CodeVaultUnavailable: the vault exists but this process could not open it.
	CodeVaultUnavailable action.Code = "VAULT_UNAVAILABLE"
	// CodeEngineUnavailable: the requested browser engine is not available.
	CodeEngineUnavailable action.Code = "ENGINE_UNAVAILABLE"
)

// Options configures a Service.
type Options struct {
	// Config is the effective configuration.
	Config config.Config
	// Dirs are the resolved directories. Data and Cache are required.
	Dirs config.Dirs
	// Version is the binary's version, written into HAR exports.
	Version string

	// Vault, when set, is the open vault to use; the Service does not close it. When nil the
	// vault in <data>/vault is opened if it exists (see NoVault).
	Vault *vault.Vault
	// NoVault runs without a vault even if one exists: placeholders are refused and nothing is
	// masked beyond what pages typed.
	NoVault bool
	// VaultSources are the key sources for opening <data>/vault. Nil means the default sources
	// (environment, key file, OS keyring).
	VaultSources []vault.KeySource

	// Resolve finds the browser binary for an engine. Nil means discovery (system Chrome first).
	Resolve func(ctx context.Context, engine string) (browser.Binary, error)
	// Launch is the template for every browser launch (extra arguments, timeouts).
	Launch launcher.Options
	// Headless, when set, overrides browser.headless.
	Headless *bool
	// SweepOrphans ends browsers a previous run left behind before the first session.
	SweepOrphans bool
	// WarmPool runs the warm pool (pool.*) in this service. Only the background service sets
	// it: the pool's browsers and its status file in the run directory are the daemon's, and an
	// engine that comes and goes with one client (an mcp process running its own, a tool call,
	// login, replay) would only start browsers it rarely hands out.
	WarmPool bool
	// ReapInterval overrides the idle reaper's tick (tests); 0 keeps the default.
	ReapInterval time.Duration
	// Restart is what happens when a session's browser crashes. Empty means never: the
	// session stays crashed. supervisor.RestartOnCrash starts a new browser in the same
	// session, which keeps the session's taint and the sites that held a secret.
	Restart supervisor.RestartPolicy

	// ProxyProbe replaces the request that checks a session's proxy before it starts (tests: a
	// fixture site and its certificate authority). An empty URL means proxy.check_url.
	ProxyProbe proxy.Probe

	// Geo adjusts the country database settings taken from the configuration (tests: a local
	// file and its row limits).
	Geo func(*geo.Options)
	// GeoExitIP configures how a proxied session's exit address is learned when the proxy check
	// did not report it. The zero value uses public echo services.
	GeoExitIP geo.ExitIPOptions

	// CfT adjusts the Chrome for Testing cache settings discovery uses (tests: a local index).
	CfT func(*cft.Options)

	// PaceConfig replaces the pacing presets (tests). Nil means pace.Defaults.
	PaceConfig func(pace.Level) pace.Config

	// Display adjusts the virtual display settings taken from the configuration (tests).
	Display func(*display.Options)

	// Logger receives diagnostics. Nil discards them. It never receives secret values.
	Logger *slog.Logger
}

// Service runs browser sessions for agents.
type Service struct {
	o        Options
	cfg      config.Config
	log      *slog.Logger
	bus      *events.Broker
	profiles *profile.Store
	mgr      *session.Manager

	vault    *vault.Vault
	ownVault bool
	vaultErr error
	// known counts the changes to the set of values the masker hides (package epoch): what a
	// session captured before a value was known is not shown to agents afterwards.
	known *epoch.Clock
	// scripts are the replay scripts agents saved in this process, by path, with the clock's
	// count when each was saved (SaveAgentReplay).
	scripts sync.Map
	masker  textMasker // every source's values; never nil after New
	// codes are the one-time codes typed in live sessions; strikes counts the values found
	// outside their secrets' own sites; held are the tabs under the secret rules and typing the
	// sessions' typing windows, both for readers that take no lock (strike.go).
	codes *codeTable
	// passwords are the texts typed as they are into password fields of live sessions, hidden
	// in what is recorded (plainpass.go).
	passwords *codeTable
	strikes   *secretlog.Strikes
	held      sync.Map
	typing    sync.Map
	// strikeGen counts the strikes of every session (see Service.StrikeGen).
	strikeGen atomic.Uint64
	// written are the names and settings agents gave that the service's lists repeat
	// (written.go).
	written writtenSet
	secrets SecretSource
	host    *HostSecrets // nil unless secrets.source includes host

	// geo is the country database, opened on first use (see geo.go).
	geo geoState
	// displays gives headed sessions a display (see display.go).
	displays *display.Manager
	// hitl is the secret-use log and the open secret requests (see secretreq.go).
	hitl hitlState
	// tel is the metrics registry and the webhook sender (see telemetry.go).
	tel *telemetry
	// rec is the action log (see recording.go).
	rec recState
	// domWant is the operator's DOM recording choice per session (see domrec.go).
	domWant domWant

	mu       sync.Mutex
	sessions map[string]*Session // by session id
	closed   bool
}

// New starts a Service. Close it when done: it closes every session it started.
func New(ctx context.Context, o Options) (*Service, error) {
	if o.Dirs.Data == "" || o.Dirs.Cache == "" {
		return nil, errors.New("runtime: data and cache directories are required")
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Service{o: o, cfg: o.Config, log: log, sessions: map[string]*Session{}, known: epoch.New()}
	tel, terr := newTelemetry(o)
	if terr != nil {
		return nil, fmt.Errorf("runtime: %w", terr)
	}
	s.tel = tel
	// The action log's per-command events are kept apart: they never push other events out of a
	// session's ring, and only readers that ask for them get them.
	s.bus = events.New(events.Config{Side: []string{record.EventActionDone}, Known: s.known})

	if err := s.openSecrets(); err != nil {
		s.bus.Close()
		return nil, err
	}
	m := s.masker
	s.bus.AddTransformer(func(e events.Event) (events.Event, bool) {
		if len(e.Data) > 0 {
			e.Data = m.MaskBytes(e.Data)
		}
		// What happens while a person has a session under a private pause stays theirs: the
		// event is marked when it is stored, and agents' readers never see it (the pause's own
		// events excepted, which tell agents to wait). Events are published with the session
		// manager's or a session's lock held: this must take neither (PrivatelyPaused does not).
		if e.Session != "" && !pauseEvent(e.Type) && s.mgr != nil && s.mgr.PrivatelyPaused(e.Session) {
			e.Private = true
		}
		// What a page sends and logs while a secret is being typed is kept from agents too
		// (the typing window, strike.go).
		if e.Session != "" && (strings.HasPrefix(e.Type, "network.") || strings.HasPrefix(e.Type, "console.")) && s.typingNow(e.Session) {
			e.Private = true
		}
		return e, true
	})

	var err error
	s.profiles, err = profile.Open(profile.Options{Root: filepath.Join(o.Dirs.Data, "profiles"), Bus: s.bus, Logger: log})
	if err != nil {
		s.closeVault()
		s.bus.Close()
		return nil, fmt.Errorf("runtime: profiles: %w", err)
	}
	ephemeral := filepath.Join(o.Dirs.Cache, "ephemeral")
	if err := os.MkdirAll(ephemeral, 0o700); err != nil {
		s.closeVault()
		s.bus.Close()
		return nil, fmt.Errorf("runtime: %w", err)
	}
	downloads := s.cfg.Downloads.Dir
	if downloads != "" {
		if err := os.MkdirAll(downloads, 0o700); err != nil {
			s.closeVault()
			s.bus.Close()
			return nil, fmt.Errorf("runtime: downloads directory: %w", err)
		}
	}
	resolve := o.Resolve
	if resolve == nil {
		resolve = s.discover
	}
	if s.displays, err = s.newDisplays(); err != nil {
		s.closeVault()
		s.bus.Close()
		return nil, fmt.Errorf("runtime: displays: %w", err)
	}
	headless := s.cfg.Browser.HeadlessFor(s.displays.Windowed())
	if o.Headless != nil {
		headless = *o.Headless
	}
	idle := s.cfg.Sessions.IdleTimeout.Std()
	if idle == 0 {
		idle = -1 // 0 in the config means never
	}
	launch := o.Launch
	if launch.InUse == nil {
		// A browser started from the Chrome for Testing cache marks its build in use until it
		// exits, so `browser prune` (from any process) leaves it alone.
		root := CfTDir(o.Dirs.Cache)
		launch.InUse = func(path string) (func(), error) { return cft.Hold(root, path) }
	}
	so := session.Options{
		Known:         s.known,
		Profiles:      s.profiles,
		EphemeralRoot: ephemeral,
		// Download folders are made here, per session id (see newSession), so a later session
		// of the same name never sees an earlier one's files.
		DownloadsRoot: "",
		RunDir:        o.Dirs.Run,
		Bus:           s.bus,
		Resolve:       resolve,
		Launch:        launch,
		Supervise:     s.supervise,
		// A session is listed while it starts; the operator may hand its secrets over then.
		OnRegister: func(id, name string) {
			if s.host != nil {
				s.host.Open(id, name)
			}
		},
		OnUnregister: func(id string) {
			if s.host != nil {
				s.host.Forget(id)
			}
		},
		Prepare:      s.prepare,
		Describe:     s.describe,
		Defaults:     session.Config{Engine: s.cfg.Sessions.Engine, Headless: &headless},
		Max:          s.cfg.Sessions.Max,
		IdleTimeout:  idle,
		EvictAfter:   s.cfg.Sessions.EvictAfter.Std(),
		LeaseTTL:     s.cfg.Sessions.LeaseTTL.Std(),
		ReapInterval: o.ReapInterval,
		PrivateReads: s.cfg.Sessions.PrivateReads,
		AgentForce:   s.cfg.Sessions.AgentForce,
		// Reads while a person has the session are the hitl setting's to allow.
		PausesPrivate: !s.cfg.HITL.AgentReadsWhilePaused,
		MaxPause:      s.cfg.HITL.MaxPause.Std(),
		Restart:       o.Restart,
		Logger:        log,
		Pool:          s.poolOptions(),
	}
	s.mgr, err = session.New(so)
	if err != nil {
		s.closeVault()
		s.bus.Close()
		return nil, fmt.Errorf("runtime: sessions: %w", err)
	}
	s.startTelemetry()
	if o.SweepOrphans {
		if res, err := s.mgr.SweepOrphans(ctx); err != nil {
			log.Warn("sweeping browsers left by an earlier run failed", "err", err)
		} else if n := len(res.Browsers.Reaped); n > 0 {
			log.Info("ended browsers left by an earlier run", "count", n)
		}
	}
	// The warm pool starts once what an earlier run left behind is gone.
	if o.WarmPool {
		s.mgr.StartPool()
	}
	s.openRecordings()
	return s, nil
}

func (s *Service) openVault() error {
	switch {
	case s.o.Vault != nil:
		s.vault = s.o.Vault
	case s.o.NoVault:
		return nil
	default:
		dir := VaultDir(s.o.Dirs)
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			return nil // no vault yet: nothing to mask, placeholders are refused
		}
		sources := s.o.VaultSources
		if sources == nil {
			var err error
			sources, err = vault.DefaultKeySources(vault.KeyConfig{Keyring: true, Configured: true})
			if err != nil {
				s.vaultErr = err
				s.log.Warn("the vault cannot be opened: no key source", "code", action.CodeOf(err))
				return nil
			}
		}
		v, err := vault.Open(dir, vault.Options{Sources: sources, DataDir: s.o.Dirs.Data, Logger: s.log})
		if err != nil {
			// Placeholders are refused and secret tools report why. Values cannot be masked
			// either, but no value can be typed by this process without the vault.
			s.vaultErr = err
			s.log.Warn("the vault cannot be opened; secrets are unavailable in this process", "code", action.CodeOf(err))
			return nil
		}
		s.vault, s.ownVault = v, true
	}
	return nil
}

// Known returns the clock that counts the changes to the set of values the service hides. A
// thing kept for agents to read later is stamped with it when it is captured and shown only
// while its stamp is fresh (package epoch).
func (s *Service) Known() *epoch.Clock { return s.known }

// textMasker hides secret values in text.
type textMasker interface {
	MaskString(s string) string
	MaskBytes(b []byte) []byte
}

// openSecrets sets up the configured secret sources: the vault, values handed over by the host
// program, both, or none.
func (s *Service) openSecrets() error {
	src := s.cfg.Secrets.Source
	if src == "" {
		src = SourceVault
	}
	if src == SourceVault || src == SourceVaultHost {
		if err := s.openVault(); err != nil {
			return err
		}
	}
	vs := &vaultSource{v: s.vault, err: s.vaultErr}
	if src == SourceHost || src == SourceVaultHost {
		var audit func(vault.AuditEntry) error
		if s.vault != nil {
			audit = s.vault.Audit
		}
		s.host = newHostSecrets(audit, s.log)
		s.host.clock = s.known
	}
	if s.vault != nil {
		s.vault.OnValue(s.known.Learn)
	}
	switch src {
	case SourceOff:
		s.secrets = offSource{}
	case SourceHost:
		s.secrets = s.host
	case SourceVaultHost:
		s.secrets = &layered{host: s.host, vault: vs}
	default:
		s.secrets = vs
	}
	s.codes = newCodeTable()
	s.passwords = newCodeTable()
	s.masker = outMasker{inner: s.secrets, codes: s.codes, written: s}
	if s.o.Dirs.Data != "" {
		s.strikes = secretlog.OpenStrikes(s.o.Dirs.Data)
	}
	return nil
}

// HostSecrets returns the store of secrets handed over by the host program, or nil when the
// configured source does not include host. Only operator channels may write to it.
func (s *Service) HostSecrets() *HostSecrets { return s.host }

// SecretsSource returns the configured secrets source name.
func (s *Service) SecretsSource() string {
	if s.cfg.Secrets.Source == "" {
		return SourceVault
	}
	return s.cfg.Secrets.Source
}

func (s *Service) closeVault() {
	if s.ownVault && s.vault != nil {
		_ = s.vault.Close()
	}
}

// VaultDir is where the vault lives.
func VaultDir(d config.Dirs) string { return filepath.Join(d.Data, "vault") }

// Close closes every session and releases what the Service holds.
func (s *Service) Close(ctx context.Context) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	rts := make([]*Session, 0, len(s.sessions))
	for _, rt := range s.sessions {
		rts = append(rts, rt)
	}
	s.mu.Unlock()
	// Tabs that close while the browsers shut down are not replaced.
	for _, rt := range rts {
		if b := rt.current(); b != nil {
			b.closing()
		}
	}
	s.endRecordings(rts)
	s.mgr.Shutdown(ctx)
	for _, rt := range rts {
		rt.close()
	}
	// The action log closes while the masker still knows every secret; anything it is asked to
	// write afterwards is withheld.
	s.closeRecordings()
	if s.host != nil {
		s.host.Close()
	}
	s.displays.Close()
	s.closeVault()
	s.closeGeo()
	s.stopTelemetry(ctx)
	s.bus.Close()
}

// CloseSession closes a session (the caller's current one when ref is empty) as
// [session.Manager.Close] does, after telling its tab layer that the session is shutting down,
// so that no replacement tab is opened while its tabs close. Use it instead of the manager's
// Close. The tabs are marked only when Close will go ahead by its own rule, and unmarked if it
// fails anyway.
func (s *Service) CloseSession(ctx context.Context, c session.Caller, ref string, force bool) (session.CloseResult, []session.Notice, error) {
	var (
		b       *Browser
		pre     []session.Notice
		current string
	)
	if ref == "" {
		// The caller's current session: Get resolves it as Close will (it is the caller's own,
		// so no read check gets in the way); its notices go with the answer.
		var info session.Info
		var err error
		if info, pre, err = s.mgr.Get(ctx, c, ""); err == nil {
			current = info.ID
		}
	}
	if ss := s.findSession(cmp.Or(ref, current)); ss != nil && s.closeAllowed(ss.Info(), c, force) {
		if rt := s.runtimeOf(ss.ID()); rt != nil {
			if b = rt.current(); b != nil {
				b.closing()
			}
		}
	}
	res, notices, err := s.mgr.Close(ctx, c, ref, force)
	if err != nil && b != nil {
		b.Tabs.CancelClosing()
	}
	return res, append(pre, notices...), err
}

// findSession finds a session by id or name, without the read check the manager's Get makes.
func (s *Service) findSession(ref string) *session.Session {
	if ref == "" {
		return nil
	}
	for _, ss := range s.mgr.Sessions() {
		if ss.ID() == ref {
			return ss
		}
	}
	for _, ss := range s.mgr.Sessions() {
		if strings.EqualFold(ss.Name(), ref) {
			return ss
		}
	}
	return nil
}

// closeAllowed is the manager's rule for Close: a session leased to another live owner closes
// only by force, and only for a person or when agents may force.
func (s *Service) closeAllowed(info session.Info, c session.Caller, force bool) bool {
	if p := info.Paused; p != nil && !c.Human && !(p.By == session.PauseByAgent && p.Owner == c.Owner) {
		return false // a person is using it: the manager refuses
	}
	l := info.Lease
	if l == nil || l.Owner == c.Owner || !l.OwnerAlive {
		return true
	}
	return force && (c.Human || s.cfg.Sessions.AgentForce)
}

// Config returns the effective configuration.
func (s *Service) Config() config.Config { return s.cfg }

// Dirs returns the directories.
func (s *Service) Dirs() config.Dirs { return s.o.Dirs }

// Version returns the binary version the Service was started with.
func (s *Service) Version() string { return s.o.Version }

// Manager returns the session manager.
func (s *Service) Manager() *session.Manager { return s.mgr }

// Profiles returns the persistent profile store.
func (s *Service) Profiles() *profile.Store { return s.profiles }

// Bus returns the event bus.
func (s *Service) Bus() *events.Broker { return s.bus }

// Vault returns the open vault, or nil with the reason it is not available (nil when there is
// simply no vault yet).
func (s *Service) Vault() (*vault.Vault, error) { return s.vault, s.vaultErr }

// Secrets returns the source that resolves secret placeholders.
func (s *Service) Secrets() SecretSource { return s.secrets }

// Mask hides every vault value in text. It is the last step of every output path.
func (s *Service) Mask(text string) string {
	if text == "" {
		return text
	}
	return s.masker.MaskString(text)
}

// MaskClipped is Mask, kept as the name the paths that carry shortened text call (results,
// recordings, replay). An ellipsis in text is never taken as the mark of a value cut short: the
// text of a page, a title or a script result is the agent's to write, so hiding "the start of a
// value before an ellipsis" would tell it whether a stored value starts with whatever it wrote.
// Only whole values are hidden here. Code that shortens page text masks it first and cuts it
// afterwards (the snapshot, the page engine's messages, the agent's deferred cuts), so a whole
// value is never cut into an unmasked start.
func (s *Service) MaskClipped(text string) string { return s.Mask(text) }

// MaskBytes is Mask for bytes.
func (s *Service) MaskBytes(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	return s.masker.MaskBytes(b)
}

// Use runs fn with the browser of the session named ref (the caller's current or default
// session when ref is empty), under the lease rules for access.
func (s *Service) Use(ctx context.Context, c session.Caller, ref string, access session.Access,
	fn func(ctx context.Context, b *Browser) error) ([]session.Notice, error) {
	sn, err := s.mgr.Use(ctx, c, ref, access, func(ctx context.Context, ss *session.Session, inst *supervisor.Instance) error {
		rt := s.runtimeOf(ss.ID())
		if rt == nil {
			return action.New(session.CodeNotFound, fmt.Sprintf("session %q is not ready", ss.Name()), "Retry in a moment.")
		}
		b, err := rt.browser(ctx, inst)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return action.Cancelled()
			}
			return err
		}
		// Secrets handed over for this connection reach the sessions it holds.
		if s.host != nil {
			if info := ss.Info(); info.Lease != nil && info.Lease.Owner == c.Owner {
				s.host.Attach(c.Owner, ss.ID())
			}
		}
		if fn == nil {
			return nil
		}
		return fn(ctx, b)
	})
	// A call cancelled while its session was being found, started or launched is reported as
	// cancelled, whatever the step that noticed it said.
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		var ae *action.Error
		if !errors.As(err, &ae) || ae.Code != action.CodeCancelled {
			err = action.Cancelled()
		}
	}
	return sn, err
}

// Session returns the runtime of a session by id, or nil.
func (s *Service) Session(id string) *Session { return s.runtimeOf(id) }

func (s *Service) runtimeOf(id string) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

// supervise is called by the session manager for every session it launches: it attaches the
// session's runtime to the browser's lifecycle.
func (s *Service) supervise(o *supervisor.Options) {
	var ss *session.Session
	for _, x := range s.mgr.Sessions() {
		if x.ID() == o.Session {
			ss = x
			break
		}
	}
	if ss == nil {
		s.log.Error("a session started that the manager does not list", "session", o.Session)
		return
	}
	rt := newSession(s, ss, o.Launch.Headless)
	s.mu.Lock()
	if old := s.sessions[ss.ID()]; old != nil {
		defer old.close()
	}
	s.sessions[ss.ID()] = rt
	s.mu.Unlock()
	prev := o.Setup
	o.Setup = func(ctx context.Context, inst *supervisor.Instance) error {
		if prev != nil {
			if err := prev(ctx, inst); err != nil {
				return err
			}
		}
		return rt.setup(ctx, inst)
	}
	go func() {
		<-ss.Done()
		s.endRecordingIfCurrent(ss.ID(), rt)
		rt.close()
		s.mu.Lock()
		if s.sessions[ss.ID()] == rt {
			delete(s.sessions, ss.ID())
		}
		s.mu.Unlock()
		if s.host != nil {
			s.host.Forget(ss.ID())
		}
		s.cancelRequests(ss.ID())
		s.domWant.forget(ss.ID())
		s.bus.CloseSession(ss.ID())
	}()
}

// sessionDir returns <data>/sessions/<session id>/<sub>, created with mode 0700. Folders are
// keyed by id, never by name: names are reused, ids are not.
func (s *Service) sessionDir(id, sub string) (string, error) {
	dir := filepath.Join(s.o.Dirs.Data, "sessions", id, sub)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// expandHome turns a leading ~ into the home directory.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// pauseEvent reports the events that announce a pause and its end.
func pauseEvent(typ string) bool {
	switch typ {
	case session.EventPaused, session.EventResumed, session.EventPauseExpired:
		return true
	}
	return false
}

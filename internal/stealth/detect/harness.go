package detect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/domrec"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/stealth"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// Options configures Start.
type Options struct {
	// BrowserPath is the browser executable (from discovery or the
	// operator's configuration). Required.
	BrowserPath string
	// Headless launches with --headless=new; otherwise a window opens,
	// which needs a display.
	Headless bool
	// Persona is the identity to apply, as a session of a profile would.
	// Nil derives one for this host from Seed and Geo.
	Persona *stealth.Persona
	// Seed and Geo derive the persona when Persona is nil. A zero Seed
	// uses a fixed one, so runs repeat; a nil Geo keeps the host's own time
	// zone and language. A run without a virtual display derives it on the
	// real display when that can be read (stealth.HostScreen).
	Seed uint64
	Geo  *stealth.Geo
	// Browser describes the binary (version and brand). Zero asks the
	// binary for its version.
	Browser stealth.BrowserInfo
	// WorkDir holds the throwaway profile. Empty makes a temporary
	// directory, removed by Close.
	WorkDir string
	// NoSandbox adds --no-sandbox, for containers without user namespaces.
	// Pages can tell; the report says so.
	NoSandbox bool
	// SoftwareGL says the machine has no GPU (CI runners): a software
	// WebGL renderer is then an accepted tell rather than a failure.
	SoftwareGL bool
	// InputMode is the humanized input mode the input checks use. Empty
	// means the product default.
	InputMode input.Mode
	// WindowOpens is how many tabs, and how many same-site popups, Run
	// opens to check that every new window has its size by its first
	// script. Zero means DefaultWindowOpens; negative skips the phase.
	WindowOpens int
	// RecordDOM records every page of the run as a session with DOM recording on does (package
	// domrec), and adds the recording checks: a page that does all a recorder watches for must see
	// no sign of it.
	RecordDOM bool
	// Display, when set, is the virtual display (package display) a headed
	// browser runs on, as a session's does: its environment and switches are
	// applied to the launch.
	Display *display.Lease
	// IdleBeforeAttach keeps the started browser untouched this long before anything attaches
	// to it, as a warm pool's browser waits for its session.
	IdleBeforeAttach time.Duration
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger

	// launchHook changes the launch just before the browser starts (tests: a deliberately
	// broken launch the checks must notice).
	launchHook func(*launcher.Options)
}

// Fixture hosts. Both are reachable only through the harness's own
// fixture site, never on the network.
const (
	// ProbeHost serves the probe pages.
	ProbeHost = "detect.test"
	// OtherHost is a second site, for cross-site frames.
	OtherHost = "detect-other.test"
)

// Harness is a browser started the way a session starts one (launch
// settings and preferences from the persona, the identity hook on every
// target, isolated worlds for every script), plus the fixture site the
// probes are served from.
type Harness struct {
	opts     Options
	log      *slog.Logger
	site     *fixtureServer
	b        *launcher.Browser
	m        *targets.Manager
	reg      *worlds.Registry
	id       *stealth.Identity
	persona  stealth.Persona
	info     stealth.BrowserInfo
	human    *input.Human
	audit    *cdp.AuditLog
	workDir  string
	ownDir   bool
	initErrs []initFailure

	// identityOff makes the identity hook do nothing, for the regression
	// guard that proves the checks notice a target the hook missed.
	identityOff atomic.Bool

	// dom records the pages when Options.RecordDOM is set; domBatches and domBytes count what it
	// delivered.
	dom        *domrec.Recorder
	domBatches atomic.Int64
	domBytes   atomic.Int64

	mu        sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

// auditCapacity keeps every call of a run in the audit log's ring.
const auditCapacity = 1 << 16

// Start launches the browser and the fixture site. Close ends both.
func Start(ctx context.Context, o Options) (_ *Harness, err error) {
	if o.BrowserPath == "" {
		return nil, errors.New("detect: no browser executable was given")
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	h := &Harness{opts: o, log: log}
	defer func() {
		if err != nil {
			h.Close()
		}
	}()

	h.info = o.Browser
	if h.info.Version == "" {
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		v, _, ch, perr := browser.ProbeVersion(pctx, o.BrowserPath)
		cancel()
		if perr != nil {
			return nil, fmt.Errorf("detect: reading the browser version: %w", perr)
		}
		h.info = stealth.BrowserInfo{Version: v, Brand: stealth.BrandForChannel(string(ch))}
	}

	host := stealth.DetectHost()
	p := o.Persona
	if p == nil {
		seed := o.Seed
		if seed == 0 {
			seed = defaultSeed
		}
		do := stealth.DeriveOptions{Seed: seed, ChromeMajor: h.info.Major(), Geo: o.Geo, Pinned: o.Geo != nil}
		if o.Display == nil {
			// On the real display when it can be read, as a session's persona is made.
			if sc, ok := stealth.HostScreen(ctx); ok {
				do.Screen = &sc
			}
		}
		if p, err = stealth.Derive(host, do); err != nil {
			return nil, fmt.Errorf("detect: deriving a persona: %w", err)
		}
	}
	h.persona = *p
	if h.id, err = stealth.NewIdentity(p, stealth.Runtime{Host: host, Browser: h.info, Headless: o.Headless}); err != nil {
		return nil, fmt.Errorf("detect: applying the persona: %w", err)
	}

	h.workDir, h.ownDir = o.WorkDir, o.WorkDir == ""
	if h.ownDir {
		if h.workDir, err = os.MkdirTemp("", "reya-detect-"); err != nil {
			return nil, err
		}
	}
	udd := filepath.Join(h.workDir, "user-data")
	if err := os.MkdirAll(udd, 0o700); err != nil {
		return nil, err
	}

	if h.site, err = newSite(); err != nil {
		return nil, err
	}

	l := h.id.Launch()
	if err := stealth.WritePrefs(udd, l.Prefs); err != nil {
		return nil, err
	}
	lo := launcher.Options{
		Path:              o.BrowserPath,
		Session:           "detect",
		UserDataDir:       udd,
		RemoveUserDataDir: true,
		EphemeralRoot:     filepath.Join(h.workDir, "tmp"),
		ManagedRoots:      []string{h.workDir},
		Headless:          o.Headless,
		Window:            l.Window,
		// The fixture site's switches are the harness's own, not an operator's, so they go with
		// the trusted engine switches: the proxy refuses every host but the two fixture hosts,
		// and the key pin names a certificate key made in this process, kept in memory only and
		// discarded with the site. This is what lets a release build (doctor --stealth) run the
		// probes; an operator's extra args still may not carry certificate switches.
		EngineArgs:   h.site.ChromeFlags(),
		Env:          l.Env,
		StartTimeout: 90 * time.Second,
		Logger:       log,
	}
	if !o.Headless {
		lo.Position = l.Position
	}
	for _, a := range l.Args {
		// As a session does: a headless window given a position stops
		// acknowledging mouse moves after a few, so it keeps its default place.
		if o.Headless && strings.HasPrefix(a, "--window-position=") {
			continue
		}
		lo.EngineArgs = append(lo.EngineArgs, a)
	}
	if d := o.Display; d != nil && !o.Headless {
		lo.Env = append(lo.Env, d.Env()...)
		lo.UnsetEnv = d.UnsetEnv()
		lo.EngineArgs = append(lo.EngineArgs, d.Args()...)
	}
	if o.NoSandbox {
		lo.ExtraArgs = append(lo.ExtraArgs, "--no-sandbox")
		lo.AllowUnsafeArgs = true
	}
	h.audit = cdp.NewAuditLog(auditCapacity)
	lo.CDP = cdp.Options{Policy: cdp.NewPolicy(cdp.ModeStandard), Audit: h.audit, Logger: log}
	if o.launchHook != nil {
		o.launchHook(&lo)
	}

	lctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	if h.b, err = launcher.Launch(lctx, lo); err != nil {
		return nil, fmt.Errorf("detect: launching the browser: %w", err)
	}
	if d := o.IdleBeforeAttach; d > 0 {
		select {
		case <-time.After(d):
		case <-lctx.Done():
			return nil, lctx.Err()
		}
	}
	if h.reg, err = worlds.New(h.b.Conn(), worlds.RandomName(), worlds.Options{Logger: log}); err != nil {
		return nil, err
	}
	h.m = targets.New(h.b.Conn(), targets.Options{
		InitTimeout: 20 * time.Second,
		Logger:      log,
		OnAttach: func(t *targets.Target) {
			if t.Type() == "page" || t.Type() == "iframe" {
				h.reg.Track(t.Session())
			}
		},
		Emit: func(e targets.Event) {
			if e.Type == targets.EventInitFailed {
				hook, _ := e.Data["hook"].(string)
				h.mu.Lock()
				h.initErrs = append(h.initErrs, initFailure{target: string(e.TargetID), hook: hook, text: fmt.Sprint(e.Data)})
				h.mu.Unlock()
			}
		},
	})
	hook := h.id.Hook()
	run := hook.Run
	hook.Run = func(ctx context.Context, t *targets.Target) error {
		if h.identityOff.Load() {
			return nil
		}
		return run(ctx, t)
	}
	h.m.AddHook(hook)
	if o.RecordDOM {
		if h.dom, err = domrec.New(domrec.Options{Worlds: h.reg, Logger: log, Deliver: func(b domrec.Batch) {
			if p, ok := h.dom.Decode(b); ok {
				h.domBatches.Add(1)
				h.domBytes.Add(int64(len(p.Events)))
			}
		}}); err != nil {
			return nil, fmt.Errorf("detect: DOM recording: %w", err)
		}
		// After the persona, as a session's recorder runs.
		h.m.AddHook(targets.Hook{Name: "domrec", Priority: targets.PriorityTabs + 10, Types: []string{"page"},
			Run: func(ctx context.Context, t *targets.Target) error { return h.dom.Attach(ctx, t.Session()) }})
	}
	if err := h.m.Start(lctx); err != nil {
		return nil, fmt.Errorf("detect: attaching to the browser: %w", err)
	}
	if h.id.ClientHintsPending() {
		h.completeBrowser(lctx)
	}

	mode := o.InputMode
	if mode == "" {
		mode = input.DefaultMode
	}
	h.human = input.NewHuman(input.HumanOptions{
		Mode: mode, Seed: input.MixSeed(p.Input.Seed, "detect"), Platform: input.HostPlatform, Speed: p.Input.SpeedFactor,
	})
	return h, nil
}

// defaultSeed makes derived personas repeat from run to run.
const defaultSeed = 20261205

// completeBrowser gives the identity the browser's full version when it
// could not be read before launch, as a session does.
func (h *Harness) completeBrowser(ctx context.Context) {
	res, err := cdproto.Call(ctx, h.b.Conn().Browser(), cdpbrowser.GetVersion, cdproto.Empty{})
	if err != nil {
		h.log.Warn("detect: reading the browser version", "err", err)
		return
	}
	info := h.info
	if _, v, ok := strings.Cut(res.Product, "/"); ok && info.Version == "" {
		info.Version = v
	}
	if err := h.id.CompleteBrowser(info); err != nil {
		h.log.Info("detect: the browser keeps its own client hints", "err", err)
	}
}

// Close ends the browser and the fixture site and removes the throwaway
// profile. It is safe to call more than once.
func (h *Harness) Close() error {
	h.closeOnce.Do(func() {
		if h.m != nil {
			h.m.Close()
		}
		if h.reg != nil {
			h.reg.Close()
		}
		if h.b != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_, h.closeErr = h.b.Close(ctx, launcher.CloseOptions{})
			cancel()
		}
		if h.site != nil {
			h.site.Close()
		}
		if h.ownDir && h.workDir != "" {
			if err := os.RemoveAll(h.workDir); err != nil && h.closeErr == nil {
				h.closeErr = err
			}
		}
	})
	return h.closeErr
}

// Persona returns the persona the browser carries.
func (h *Harness) Persona() stealth.Persona { return h.persona }

// Identity returns the identity applied to the browser.
func (h *Harness) Identity() *stealth.Identity { return h.id }

// Browser returns the running browser.
func (h *Harness) Browser() *launcher.Browser { return h.b }

// Targets returns the browser's target manager.
func (h *Harness) Targets() *targets.Manager { return h.m }

// Worlds returns the isolated-world registry every probe read goes
// through.
func (h *Harness) Worlds() *worlds.Registry { return h.reg }

// Audit returns the log of every protocol call made on the browser.
func (h *Harness) Audit() *cdp.AuditLog { return h.audit }

// Headless reports the launch mode.
func (h *Harness) Headless() bool { return h.opts.Headless }

// initFailure is one target.init_failed event.
type initFailure struct {
	target string
	hook   string // the failed hook, "resume", or targets.HookWithheld
	text   string
}

// initFailures returns the init pipeline's failure reports so far.
func (h *Harness) initFailures() []initFailure {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.initErrs)
}

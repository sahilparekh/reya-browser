package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cft"
	"github.com/sahilparekh/reya-browser/internal/config"
)

// CfTDir returns where Chrome for Testing builds are cached.
func CfTDir(cacheDir string) string { return filepath.Join(cacheDir, "engines", "cft") }

// NewCfT opens the Chrome for Testing cache. With neverDownload it never touches the network.
func NewCfT(cacheDir string, neverDownload bool, mod func(*cft.Options)) (*cft.Manager, error) {
	o := cft.Options{Dir: CfTDir(cacheDir), NeverDownload: neverDownload}
	if mod != nil {
		mod(&o)
	}
	return cft.New(o)
}

// cftSource is the cache as discovery sees it: a request for the default build ("pinned") that
// no stable-channel build answers takes the newest build installed, so a build installed by
// version or milestone is found too.
type cftSource struct{ m *cft.Manager }

func (s cftSource) Installed(ctx context.Context, version string) ([]browser.Binary, error) {
	bins, err := s.m.Source().Installed(ctx, version)
	if err != nil || len(bins) > 0 || version != "pinned" {
		return bins, err
	}
	in, ok := s.m.Newest()
	if !ok {
		return nil, nil
	}
	return s.m.Source().Installed(ctx, in.Version)
}

func (s cftSource) Install(ctx context.Context, version string) (browser.Binary, error) {
	return s.m.Source().Install(ctx, version)
}

// DiscoverOptions maps browser.source and browser.auto_install onto discovery: auto considers
// installed browsers and then cached Chrome for Testing builds; system only installed browsers;
// cft only cached builds. A download happens only with auto_install. The warnings say why the
// cache cannot be consulted.
func DiscoverOptions(b config.Browser, cacheDir string, mod func(*cft.Options)) (browser.DiscoverOpts, []string) {
	o := browser.DiscoverOpts{AutoDownload: b.AutoInstall}
	if b.Source == "system" {
		return o, nil
	}
	if b.Source == "cft" {
		o.Channel = browser.ChannelCfT
	}
	if _, err := os.Lstat(CfTDir(cacheDir)); errors.Is(err, fs.ErrNotExist) && !b.AutoInstall {
		return o, nil // nothing was ever installed, and nothing may be downloaded
	}
	m, err := NewCfT(cacheDir, !b.AutoInstall, mod)
	if err != nil {
		return o, []string{"the Chrome for Testing cache cannot be used: " + err.Error()}
	}
	o.CfT = cftSource{m}
	return o, nil
}

// Discover finds the browser sessions would use, as the configuration says (see
// DiscoverOptions), with the operator's environment (REYA_BROWSER_CHROME_PATH) first.
func Discover(ctx context.Context, b config.Browser, cacheDir string, mod func(*cft.Options)) (browser.Binary, []string, error) {
	o, warnings := DiscoverOptions(b, cacheDir, mod)
	bin, err := browser.Resolve(ctx, o)
	return bin, warnings, err
}

// discover resolves the browser binary of a session.
func (s *Service) discover(ctx context.Context, engine string) (browser.Binary, error) {
	if engine != "" && engine != browser.EngineChrome {
		return browser.Binary{}, action.New(CodeEngineUnavailable, fmt.Sprintf("engine %q is not available in this build", engine),
			`Use engine "chrome".`)
	}
	bin, warnings, err := Discover(ctx, s.cfg.Browser, s.o.Dirs.Cache, s.o.CfT)
	for _, w := range warnings {
		s.log.Warn(w)
	}
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		return browser.Binary{}, action.Cancelled()
	}
	return bin, err
}

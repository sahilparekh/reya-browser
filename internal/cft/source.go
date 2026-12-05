package cft

import (
	"context"

	"github.com/sahilparekh/reya-browser/internal/browser"
)

// Source adapts a Manager to browser.CfTSource, the hook discovery calls
// after every installed browser was rejected.
func (m *Manager) Source() browser.CfTSource { return source{m} }

type source struct{ m *Manager }

func (s source) Installed(_ context.Context, version string) ([]browser.Binary, error) {
	ins, err := s.m.Installed(version)
	if err != nil {
		return nil, err
	}
	out := make([]browser.Binary, 0, len(ins))
	for _, in := range ins {
		out = append(out, binaryOf(in))
	}
	return out, nil
}

func (s source) Install(ctx context.Context, version string) (browser.Binary, error) {
	in, err := s.m.Install(ctx, version)
	if err != nil {
		return browser.Binary{}, err
	}
	return binaryOf(in), nil
}

func binaryOf(in Install) browser.Binary {
	src := browser.SourceCfTCache
	if in.Downloaded {
		src = browser.SourceCfTDownload
	}
	return browser.Binary{Engine: browser.EngineChrome, Channel: browser.ChannelCfT, Path: in.Path,
		Version: in.Version, Major: majorOf(in.Version), Source: src}
}

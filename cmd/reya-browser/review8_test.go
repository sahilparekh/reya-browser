package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/stealth/geo"
)

// review8DoctorEnv is a doctor environment that never looks at the host's browsers or service.
func review8DoctorEnv(dirs config.Dirs, cfg config.Config) doctorEnv {
	return doctorEnv{
		load:    func() (*config.Loaded, error) { return &config.Loaded{Config: cfg}, nil },
		dirs:    func() (config.Dirs, error) { return dirs, nil },
		running: func(config.Config, config.Dirs) (bool, *health) { return false, nil },
		discover: func(context.Context, config.Browser, string) (browser.Binary, []string, error) {
			return browser.Binary{Engine: "chrome", Channel: browser.ChannelStable, Path: "/opt/chrome", Version: "140.0.7339.80",
				Major: 140, Source: browser.SourceSystem}, nil, nil
		},
	}
}

func review8Doctor(t *testing.T, env doctorEnv) (doctorReport, string) {
	t.Helper()
	var out, errb bytes.Buffer
	runDoctor([]string{"--json"}, env, &out, &errb)
	var rep doctorReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	return rep, out.String() + errb.String()
}

// After a proxied session has put the country database into the cache, doctor reports that copy,
// read from the cache's metadata without downloading or writing anything.
func TestReviewDoctorGeoIgnoresCachedDatabase(t *testing.T) {
	dirs := testDirs(t)
	csv := filepath.Join(t.TempDir(), "countries.csv")
	if err := os.WriteFile(csv, []byte("81.2.69.0,81.2.69.255,DE\n81.2.70.0,81.2.70.255,JP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// What a session does: the same options, one lookup.
	o := runtime.GeoOptions(dirs.Cache, "auto", csv)
	o.Limits.MinRows = -1
	p, err := geo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.LookupCountry(ctx, netip.MustParseAddr("81.2.69.160")); err != nil {
		t.Fatal(err)
	}
	if st := p.Status(); st.Release == "" {
		t.Fatalf("the session's provider has no release either: %+v", st)
	}
	_ = p.Close()

	cfg := config.Default(dirs)
	cfg.Geo.URL = csv
	rep, raw := review8Doctor(t, review8DoctorEnv(dirs, cfg))
	for _, c := range rep.Checks {
		if c.Name != "geo" {
			continue
		}
		if c.Details["release"] == nil || strings.Contains(c.Summary, "not downloaded yet") {
			t.Errorf("doctor does not see the cached database: %+v", c)
		}
		return
	}
	t.Fatalf("no geo check:\n%s", raw)
}

// doctor prints nothing of a credential put in a configured URL, even when the configuration is
// refused, and creates no geo cache.
func TestReviewDoctorHidesURLCredentials(t *testing.T) {
	dirs := testDirs(t)
	const pw = "Doctor-Url-Pass-7731"
	cfg := config.Default(dirs)
	cfg.Geo.URL = "https://user:" + pw + "@db.example/countries.csv"
	cfg.Proxy.CheckURL = "https://user:" + pw + "@check.example/"
	_, raw := review8Doctor(t, review8DoctorEnv(dirs, cfg))
	if strings.Contains(raw, pw) {
		t.Errorf("doctor printed a URL password:\n%s", raw)
	}
	if !strings.Contains(raw, `"fail"`) {
		t.Errorf("a URL with credentials was accepted:\n%s", raw)
	}
	if _, err := os.Stat(runtime.GeoDir(dirs.Cache)); !errors.Is(err, os.ErrNotExist) {
		t.Error("doctor created the geo cache")
	}
}

// `browser list` on a host where nothing was ever installed does not create the Chrome for
// Testing cache directory.
func TestReviewBrowserListCreatesCache(t *testing.T) {
	dirs := testDirs(t)
	env := browserEnv{dirs: func() (config.Dirs, error) { return dirs, nil },
		running: func(config.Dirs) bool { return false }}
	var out, errb bytes.Buffer
	if code := runBrowser([]string{"list"}, env, &out, &errb); code != 0 {
		t.Fatalf("list: %d %s%s", code, out.String(), errb.String())
	}
	if _, err := os.Stat(runtime.CfTDir(dirs.Cache)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("browser list created %s", runtime.CfTDir(dirs.Cache))
	}
}

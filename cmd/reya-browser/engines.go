package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cft"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// browserEnv is what the browser command needs; tests point it at a fake index.
type browserEnv struct {
	dirs func() (config.Dirs, error)
	// ensure makes the application directories (install only); nil makes none.
	ensure func(config.Dirs) error
	// running reports whether the background service runs (prune leaves builds alone then).
	running func(config.Dirs) bool
	cft     func(*cft.Options)
}

func defaultBrowserEnv() browserEnv {
	return browserEnv{
		// Only install makes directories; list and prune leave a host without a cache as it is.
		dirs:   config.ResolveDirs,
		ensure: config.Dirs.Ensure,
		running: func(d config.Dirs) bool {
			loaded, err := config.LoadDefault()
			if err != nil {
				return false
			}
			return newController(loaded.Config, d).running()
		},
	}
}

const browserUsage = `usage: reya-browser browser <install|list|prune> [arguments]

  install [stable|beta|dev|canary|MILESTONE|VERSION]
          download, verify and cache Chrome for Testing (default stable)
  list    list the cached builds (--json for JSON)
  prune   remove cached builds but the newest (--keep N, default 1); a build a running
          browser uses is always kept

Sessions use an installed Google Chrome or Chromium first and a cached build when none is found
(browser.source = "auto"); browser.source = "cft" uses only cached builds. Nothing is downloaded
by a session unless browser.auto_install is true.
`

// runBrowser manages the Chrome for Testing cache.
func runBrowser(args []string, env browserEnv, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stderr, browserUsage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "reya-browser browser:", err)
		return 1
	}
	d, err := env.dirs()
	if err != nil {
		return fail(err)
	}
	switch args[0] {
	case "install":
		fs := flag.NewFlagSet("browser install", flag.ContinueOnError)
		fs.SetOutput(stderr)
		quiet := fs.Bool("quiet", false, "no progress lines")
		if err := fs.Parse(args[1:]); err != nil {
			return usageCode(err)
		}
		if fs.NArg() > 1 {
			fmt.Fprint(stderr, browserUsage)
			return 2
		}
		spec := "stable"
		if fs.NArg() == 1 {
			spec = fs.Arg(0)
		}
		if _, err := cft.ParseSpec(spec); err != nil {
			fmt.Fprintln(stderr, "reya-browser browser install:", err)
			return 2
		}
		if env.ensure != nil {
			if err := env.ensure(d); err != nil {
				return fail(err)
			}
		}
		last := ""
		m, err := runtime.NewCfT(d.Cache, false, func(o *cft.Options) {
			if !*quiet {
				o.Progress = func(p cft.Progress) {
					line := fmt.Sprintf("%s %s", p.Phase, p.Version)
					if p.Total > 0 {
						line += fmt.Sprintf(" %d%%", p.Bytes*100/p.Total)
					}
					if line != last {
						last = line
						fmt.Fprintln(stderr, line)
					}
				}
				o.ProgressInterval = time.Second
			}
			if env.cft != nil {
				env.cft(o)
			}
		})
		if err != nil {
			return fail(err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		in, err := m.Install(ctx, spec)
		if err != nil {
			return fail(err)
		}
		how := "already cached"
		if in.Downloaded {
			how = "installed"
		}
		fmt.Fprintf(stdout, "Chrome for Testing %s %s: %s\n", in.Version, how, in.Path)
		if libs, err := cft.MissingLibraries(in.Path); err == nil && len(libs) > 0 {
			fmt.Fprintf(stdout, "missing system libraries: %s (install them with your package manager)\n", strings.Join(libs, ", "))
		}
		return 0
	case "list":
		fs := flag.NewFlagSet("browser list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		jsonOut := fs.Bool("json", false, "print JSON")
		if err := fs.Parse(args[1:]); err != nil {
			return usageCode(err)
		}
		dir := runtime.CfTDir(d.Cache)
		var all []cft.Install
		if cached, err := cacheExists(dir); err != nil {
			return fail(err)
		} else if cached {
			m, err := runtime.NewCfT(d.Cache, true, env.cft)
			if err != nil {
				return fail(err)
			}
			if all, err = m.List(); err != nil {
				return fail(err)
			}
			dir = m.Dir()
		}
		if *jsonOut {
			type row struct {
				Version  string `json:"version"`
				Platform string `json:"platform"`
				Channel  string `json:"channel,omitempty"`
				Path     string `json:"path"`
			}
			rows := make([]row, 0, len(all))
			for _, in := range all {
				rows = append(rows, row{in.Version, string(in.Platform), in.Channel, in.Path})
			}
			b, _ := json.MarshalIndent(map[string]any{"dir": dir, "builds": rows}, "", "  ")
			fmt.Fprintln(stdout, string(b))
			return 0
		}
		if len(all) == 0 {
			fmt.Fprintf(stdout, "no Chrome for Testing build is cached in %s\n", dir)
			return 0
		}
		for _, in := range all {
			ch := in.Channel
			if ch == "" {
				ch = "-"
			}
			fmt.Fprintf(stdout, "%-16s %-8s %s\n", in.Version, ch, in.Path)
		}
		return 0
	case "prune":
		fs := flag.NewFlagSet("browser prune", flag.ContinueOnError)
		fs.SetOutput(stderr)
		keep := fs.Int("keep", 1, "how many of the newest builds to keep")
		force := fs.Bool("force", false, "prune even while the background service runs (builds in use are still kept)")
		if err := fs.Parse(args[1:]); err != nil {
			return usageCode(err)
		}
		if *keep < 0 || fs.NArg() > 0 {
			fmt.Fprint(stderr, browserUsage)
			return 2
		}
		if !*force && env.running != nil && env.running(d) {
			fmt.Fprintln(stderr, "reya-browser browser prune: the background service runs and its sessions may use a cached build; stop it first (or pass --force)")
			return 1
		}
		if cached, err := cacheExists(runtime.CfTDir(d.Cache)); err != nil {
			return fail(err)
		} else if !cached {
			fmt.Fprintln(stdout, "nothing to remove")
			return 0
		}
		m, err := runtime.NewCfT(d.Cache, true, env.cft)
		if err != nil {
			return fail(err)
		}
		// A build a running browser uses (in any process) is never removed; --force only
		// skips the check for the background service.
		removed, inUse, err := m.PruneInUse(*keep)
		if err != nil {
			return fail(err)
		}
		if len(removed) == 0 {
			fmt.Fprintln(stdout, "nothing to remove")
		} else {
			fmt.Fprintf(stdout, "removed %s\n", strings.Join(removed, ", "))
		}
		if len(inUse) > 0 {
			fmt.Fprintf(stdout, "in use, kept: %s\n", strings.Join(inUse, ", "))
		}
		return 0
	}
	fmt.Fprintf(stderr, "reya-browser browser: unknown action %q\n", args[0])
	fmt.Fprint(stderr, browserUsage)
	return 2
}

// cacheExists reports whether the Chrome for Testing cache directory is there, without making it.
func cacheExists(dir string) (bool, error) {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, fmt.Errorf("%s is not a directory", dir)
	}
	return true, nil
}

func usageCode(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

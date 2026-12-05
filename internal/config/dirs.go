// Package config resolves Reya Browser's configuration and on-disk directories.
//
// Directory layout:
//
//	            macOS                                         Linux
//	data        ~/Library/Application Support/reya-browser    ${XDG_DATA_HOME:-~/.local/share}/reya-browser
//	config      <data>/config.toml                            ${XDG_CONFIG_HOME:-~/.config}/reya-browser/config.toml
//	cache       ~/Library/Caches/reya-browser                 ${XDG_CACHE_HOME:-~/.cache}/reya-browser
//	run         <data>/run                                    ${XDG_RUNTIME_DIR}/reya-browser, else <data>/run
//	logs        ~/Library/Logs/reya-browser                   <data>/logs
//
// On Windows:
//
//	data        %LOCALAPPDATA%\reya-browser   (else %USERPROFILE%\AppData\Local\reya-browser)
//	config      %APPDATA%\reya-browser        (else %USERPROFILE%\AppData\Roaming\reya-browser)
//	cache       <data>\cache
//	run         <data>\run
//	logs        <data>\logs
//
// REYA_BROWSER_HOME overrides everything: data = $REYA_BROWSER_HOME, with config.toml, cache/, run/
// and logs/ under it. Tests and Docker use it.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

const appName = "reya-browser"

// HomeEnv overrides all directories when set.
const HomeEnv = "REYA_BROWSER_HOME"

// Dirs holds the resolved absolute directories.
type Dirs struct {
	Data   string // profiles, vault, sessions, downloads
	Config string // directory containing config.toml
	Cache  string // downloaded engines (Chrome for Testing)
	Run    string // socket, pid, spawn lock, api token
	Logs   string
}

// ConfigFile is the path of config.toml.
func (d Dirs) ConfigFile() string { return filepath.Join(d.Config, "config.toml") }

// env abstracts environment lookup so tests can resolve any OS's layout deterministically.
type env struct {
	goos   string
	home   string
	getenv func(string) string
}

// ResolveDirs returns the directories for the current OS and environment.
func ResolveDirs() (Dirs, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Dirs{}, fmt.Errorf("resolve home directory: %w", err)
	}
	return resolve(env{goos: goos(), home: home, getenv: os.Getenv})
}

func resolve(e env) (Dirs, error) {
	if h := e.getenv(HomeEnv); h != "" {
		if !filepath.IsAbs(h) {
			return Dirs{}, fmt.Errorf("%s must be an absolute path, got %q", HomeEnv, h)
		}
		h = filepath.Clean(h)
		return Dirs{
			Data:   h,
			Config: h,
			Cache:  filepath.Join(h, "cache"),
			Run:    filepath.Join(h, "run"),
			Logs:   filepath.Join(h, "logs"),
		}, nil
	}
	if e.home == "" {
		return Dirs{}, errors.New("home directory is empty")
	}
	switch e.goos {
	case "darwin":
		data := filepath.Join(e.home, "Library", "Application Support", appName)
		return Dirs{
			Data:   data,
			Config: data,
			Cache:  filepath.Join(e.home, "Library", "Caches", appName),
			Run:    filepath.Join(data, "run"),
			Logs:   filepath.Join(e.home, "Library", "Logs", appName),
		}, nil
	case "linux":
		data := filepath.Join(xdg(e, "XDG_DATA_HOME", ".local/share"), appName)
		run := filepath.Join(data, "run")
		if r := e.getenv("XDG_RUNTIME_DIR"); r != "" && filepath.IsAbs(r) {
			run = filepath.Join(r, appName)
		}
		return Dirs{
			Data:   data,
			Config: filepath.Join(xdg(e, "XDG_CONFIG_HOME", ".config"), appName),
			Cache:  filepath.Join(xdg(e, "XDG_CACHE_HOME", ".cache"), appName),
			Run:    run,
			Logs:   filepath.Join(data, "logs"),
		}, nil
	case "windows":
		data := filepath.Join(appData(e, "LOCALAPPDATA", "AppData/Local"), appName)
		return Dirs{
			Data:   data,
			Config: filepath.Join(appData(e, "APPDATA", "AppData/Roaming"), appName),
			Cache:  filepath.Join(data, "cache"),
			Run:    filepath.Join(data, "run"),
			Logs:   filepath.Join(data, "logs"),
		}, nil
	default:
		return Dirs{}, fmt.Errorf("unsupported OS %q: reya-browser supports darwin, linux and windows", e.goos)
	}
}

// xdg returns $name if it is an absolute path (per the XDG spec, relative values are ignored),
// else ~/<fallback>.
func xdg(e env, name, fallback string) string {
	if v := e.getenv(name); v != "" && filepath.IsAbs(v) {
		return filepath.Clean(v)
	}
	return filepath.Join(e.home, filepath.FromSlash(fallback))
}

// appData returns $name if it is an absolute path, else <home>/<fallback>.
func appData(e env, name, fallback string) string { return xdg(e, name, fallback) }

// Ensure creates every directory with mode 0700 and tightens existing ones that are group/world
// accessible. Symlinked directories are refused: they could redirect the vault or the socket.
// On Windows "private" is an access list that admits only the current user, SYSTEM and
// Administrators (package osperm); a new directory gets it before anything is written inside.
func (d Dirs) Ensure() error {
	for _, p := range []string{d.Data, d.Config, d.Cache, d.Run, d.Logs} {
		if err := ensureDir(p); err != nil {
			return err
		}
	}
	return nil
}

func ensureDir(p string) error {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(p, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", p, err)
		}
		if runtime.GOOS == "windows" {
			// MkdirAll's mode means nothing there: the folder inherits its parent's access list.
			if err := osperm.Restrict(p, 0o700); err != nil {
				return fmt.Errorf("make %s private: %w", p, err)
			}
		}
		return nil
	case err != nil:
		return fmt.Errorf("stat %s: %w", p, err)
	case fi.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("refusing to use %s: it is a symlink", p)
	case !fi.IsDir():
		return fmt.Errorf("%s exists and is not a directory", p)
	case osperm.OwnedByOther(p, fi) && runtime.GOOS == "windows":
		return fmt.Errorf("refusing to use %s: it belongs to another user", p)
	case osperm.TooOpen(p, fi, 0o077):
		if err := osperm.Restrict(p, 0o700); err != nil {
			return fmt.Errorf("tighten permissions on %s: %w", p, err)
		}
	}
	return nil
}

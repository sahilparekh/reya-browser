package config

import "testing"

// TestDirsTable checks the data, config, cache, run and logs layout for every supported setup.
//
// Test 10-CFG-02: REYA_BROWSER_HOME, XDG variables and macOS paths resolve to the documented table,
// including the config file path.
func TestDirsTable(t *testing.T) {
	cases := []struct {
		name       string
		goos, home string
		vars       map[string]string
		want       Dirs
		configFile string
	}{
		{
			name: "macOS", goos: "darwin", home: "/Users/u",
			want: Dirs{
				Data:   "/Users/u/Library/Application Support/reya-browser",
				Config: "/Users/u/Library/Application Support/reya-browser",
				Cache:  "/Users/u/Library/Caches/reya-browser",
				Run:    "/Users/u/Library/Application Support/reya-browser/run",
				Logs:   "/Users/u/Library/Logs/reya-browser",
			},
			configFile: "/Users/u/Library/Application Support/reya-browser/config.toml",
		},
		{
			name: "macOS ignores XDG", goos: "darwin", home: "/Users/u",
			vars: map[string]string{"XDG_DATA_HOME": "/x", "XDG_RUNTIME_DIR": "/run/user/1"},
			want: Dirs{
				Data:   "/Users/u/Library/Application Support/reya-browser",
				Config: "/Users/u/Library/Application Support/reya-browser",
				Cache:  "/Users/u/Library/Caches/reya-browser",
				Run:    "/Users/u/Library/Application Support/reya-browser/run",
				Logs:   "/Users/u/Library/Logs/reya-browser",
			},
			configFile: "/Users/u/Library/Application Support/reya-browser/config.toml",
		},
		{
			name: "Linux defaults", goos: "linux", home: "/home/u",
			want: Dirs{
				Data:   "/home/u/.local/share/reya-browser",
				Config: "/home/u/.config/reya-browser",
				Cache:  "/home/u/.cache/reya-browser",
				Run:    "/home/u/.local/share/reya-browser/run",
				Logs:   "/home/u/.local/share/reya-browser/logs",
			},
			configFile: "/home/u/.config/reya-browser/config.toml",
		},
		{
			name: "Linux XDG", goos: "linux", home: "/home/u",
			vars: map[string]string{
				"XDG_DATA_HOME": "/xd", "XDG_CONFIG_HOME": "/xc", "XDG_CACHE_HOME": "/xk", "XDG_RUNTIME_DIR": "/run/user/1000",
			},
			want: Dirs{
				Data:   "/xd/reya-browser",
				Config: "/xc/reya-browser",
				Cache:  "/xk/reya-browser",
				Run:    "/run/user/1000/reya-browser",
				Logs:   "/xd/reya-browser/logs",
			},
			configFile: "/xc/reya-browser/config.toml",
		},
		{
			name: "REYA_BROWSER_HOME wins on Linux", goos: "linux", home: "/home/u",
			vars:       map[string]string{HomeEnv: "/data", "XDG_DATA_HOME": "/xd"},
			want:       Dirs{Data: "/data", Config: "/data", Cache: "/data/cache", Run: "/data/run", Logs: "/data/logs"},
			configFile: "/data/config.toml",
		},
		{
			name: "REYA_BROWSER_HOME wins on macOS", goos: "darwin", home: "/Users/u",
			vars:       map[string]string{HomeEnv: "/data/"},
			want:       Dirs{Data: "/data", Config: "/data", Cache: "/data/cache", Run: "/data/run", Logs: "/data/logs"},
			configFile: "/data/config.toml",
		},
	}
	for _, c := range cases {
		got, err := resolve(envOf(c.goos, c.home, c.vars))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s:\ngot  %+v\nwant %+v", c.name, got, c.want)
		}
		if got.ConfigFile() != c.configFile {
			t.Errorf("%s: config file %s, want %s", c.name, got.ConfigFile(), c.configFile)
		}
	}
	if _, err := resolve(envOf("linux", "/home/u", map[string]string{HomeEnv: "relative"})); err == nil {
		t.Error("relative REYA_BROWSER_HOME accepted")
	}
}

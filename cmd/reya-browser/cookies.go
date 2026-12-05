package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/cookiestore"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// isCookiesCommand reports `profile cookies …`, an operator command: the agent's profile tool
// has no such action, and no HTTP route reaches it.
func isCookiesCommand(args []string) bool {
	return len(args) >= 2 && args[0] == "profile" && args[1] == "cookies"
}

// cookiesEnv is what the cookie export needs; tests replace the key sources.
type cookiesEnv struct {
	dirs func() (config.Dirs, error)
	// keys returns the keys for a profile's keychain mode (nil: cookiestore.DefaultKeys).
	keys func(mode cookiestore.KeychainMode) []cookiestore.Key
}

const cookiesUsage = `usage: reya-browser profile cookies PROFILE [--site HOST]… [--name NAME]… [--format json|netscape] [--values]

Export the cookies of a kept profile while no session uses it. Without --values no cookie value
is read: the export lists names, hosts, flags and expiry only. With --values the output holds
the values in clear text; keep it private. The netscape format (cookies.txt, read by curl, wget
and yt-dlp) needs --values. A summary goes to standard error.

Flags:
`

// runCookies exports a profile's cookies.
func runCookies(args []string, env cookiesEnv, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("profile cookies", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var sites, names []string
	fs.Func("site", "keep cookies of this host's site (repeatable)", func(s string) error {
		h, err := cookiestore.NormalizeHost(s)
		if err != nil {
			return err
		}
		sites = append(sites, h)
		return nil
	})
	fs.Func("name", "keep cookies with this name (repeatable)", func(s string) error {
		names = append(names, s)
		return nil
	})
	format := fs.String("format", "json", "json or netscape")
	values := fs.Bool("values", false, "read and print the cookie values")
	fs.Usage = func() {
		fmt.Fprint(stderr, cookiesUsage)
		fs.PrintDefaults()
	}
	// The profile name may come before or after the flags.
	var name string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return usageCode(err)
	}
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return usageCode(err)
		}
	}
	if name == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	switch *format {
	case "json":
	case "netscape":
		if !*values {
			fmt.Fprintln(stderr, "reya-browser profile cookies: the netscape format holds cookie values; add --values, or use --format json")
			return 2
		}
	default:
		fmt.Fprintf(stderr, "reya-browser profile cookies: unknown format %q (json or netscape)\n", *format)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "reya-browser profile cookies:", err)
		return 1
	}
	d, err := env.dirs()
	if err != nil {
		return fail(err)
	}
	store, err := profile.Open(profile.Options{Root: filepath.Join(d.Data, "profiles")})
	if err != nil {
		return fail(err)
	}
	// Holding the profile's lock keeps any session from starting on it while it is read; the
	// browser's own lock is checked as well.
	b, err := store.Acquire(name, "cookie export")
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser profile cookies:", err)
		fmt.Fprintln(stderr, "Close the sessions on this profile (or stop the background service) first.")
		return 1
	}
	defer b.Release()
	meta, err := b.Meta()
	if err != nil {
		return fail(err)
	}
	o := cookiestore.Options{UserDataDir: b.UserDataDir(), Values: *values,
		Filter: cookiestore.Filter{Hosts: sites, Site: len(sites) > 0, Names: names}}
	mode := cookiestore.KeychainMock
	if meta.RealKeychain() {
		mode = cookiestore.KeychainReal
	}
	if *values {
		// Only an export of values decrypts anything; without one no key source is asked.
		if env.keys != nil {
			o.Keys = env.keys(mode)
		} else {
			o.Keys = profileKeys(goruntime.GOOS, mode)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	res, err := cookiestore.Read(ctx, o)
	if err != nil {
		if errors.Is(err, cookiestore.ErrNoDatabase) {
			fmt.Fprintf(stderr, "profile %s has no cookies yet\n", name)
			if *format == "json" {
				fmt.Fprintln(stdout, "[]")
			}
			return 0
		}
		return fail(err)
	}
	var rep cookiestore.ExportReport
	if *format == "netscape" {
		// A cookie with both a plain and an encrypted value has no value the browser would use
		// (it refuses to load it); it is counted as conflicting and left out.
		usable := slices.DeleteFunc(slices.Clone(res.Cookies), func(c cookiestore.Cookie) bool {
			return c.State == cookiestore.ValueConflicting
		})
		rep, err = cookiestore.WriteNetscape(stdout, usable)
	} else {
		err = cookiestore.WriteJSON(stdout, res.Cookies, *values)
		rep.Written = len(res.Cookies)
	}
	if err != nil {
		return fail(err)
	}
	fmt.Fprintln(stderr, cookieSummary(name, res, rep, *values))
	return 0
}

// profileKeys are the keys for a profile launched by this program: the fixed password of the
// mock keychain (macOS) or the basic store (Linux) unless the profile uses the OS keychain, whose
// item may be Chrome's or Chromium's.
func profileKeys(goos string, mode cookiestore.KeychainMode) []cookiestore.Key {
	keys := cookiestore.DefaultKeys(goos, mode, cookiestore.BrandChrome)
	if mode == cookiestore.KeychainReal {
		for _, k := range cookiestore.DefaultKeys(goos, mode, cookiestore.BrandChromium) {
			if k.Name == "keychain" || k.Name == "keyring" {
				k.Name += "-chromium"
				keys = append(keys, k)
			}
		}
	}
	return keys
}

// cookieSummary says what was exported and what could not be, never with a value.
func cookieSummary(name string, res *cookiestore.Result, rep cookiestore.ExportReport, values bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "profile %s: %d cookie(s) exported of %d stored", name, rep.Written, res.Rows)
	if res.Expired > 0 {
		fmt.Fprintf(&b, "; %d expired left out", res.Expired)
	}
	if values {
		fmt.Fprintf(&b, "; %d undecryptable", res.Undecryptable)
	} else {
		b.WriteString("; values not read")
	}
	fmt.Fprintf(&b, "; %d conflicting", res.Conflicting)
	if rep.Partitioned+rep.Unreadable+rep.Unrepresentable > 0 {
		fmt.Fprintf(&b, "; skipped: %d partitioned, %d unreadable, %d not representable", rep.Partitioned, rep.Unreadable, rep.Unrepresentable)
	}
	for _, k := range slices.Sorted(maps.Keys(res.KeyErrors)) {
		fmt.Fprintf(&b, "\nkey %s: %s", k, res.KeyErrors[k])
	}
	if values && rep.Written > 0 {
		b.WriteString("\nthe output holds cookie values in clear text: keep it private")
	}
	return b.String()
}

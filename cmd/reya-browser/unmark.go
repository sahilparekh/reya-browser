package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// isUnmarkCommand reports `profile unmark …`, an operator command: the agent's profile tool has
// no such action, and no HTTP route reaches it.
func isUnmarkCommand(args []string) bool {
	return len(args) >= 2 && args[0] == "profile" && args[1] == "unmark"
}

// runUnmark clears scripted-site marks of a kept profile: `profile unmark PROFILE SITE…` (SITE
// may be * for all of them; * also replaces a marks file that cannot be read). The profile must
// not be in use: the marks are edited under its lock. A SITE that is not a site is a usage error.
func runUnmark(args []string, dirs func() (config.Dirs, error), stdout, stderr io.Writer) int {
	usage := func() {
		fmt.Fprintln(stderr, "usage: reya-browser profile unmark PROFILE SITE… (SITE may be * for every site)")
		fmt.Fprintln(stderr, "Clears the marks left where the agent ran script or rewrote responses, so secrets are typed there again.")
		fmt.Fprintln(stderr, "* also replaces a marks file that cannot be read.")
	}
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		usage()
		return 0
	}
	if len(args) < 2 {
		usage()
		return 2
	}
	for _, s := range args[1:] {
		if err := runtime.CheckSite(s); err != nil {
			fmt.Fprintln(stderr, "reya-browser:", err)
			usage()
			return 2
		}
	}
	d, err := dirs()
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		return 1
	}
	store, err := profile.Open(profile.Options{Root: filepath.Join(d.Data, "profiles")})
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		return 1
	}
	r, err := runtime.UnmarkScriptedSitesReport(store, args[0], args[1:]...)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		if store.InUseBy(args[0]) != "" {
			fmt.Fprintln(stderr, "Close the sessions on this profile (or stop the background service) first.")
		}
		return 1
	}
	if r.Replaced != "" {
		fmt.Fprintf(stdout, "profile %s: %s; replaced it with an empty one (no site marked)\n", args[0], r.Replaced)
	}
	if len(r.Cleared) > 0 {
		fmt.Fprintf(stdout, "profile %s: cleared: %s\n", args[0], strings.Join(r.Cleared, ", "))
	}
	for _, s := range r.NotMarked {
		fmt.Fprintf(stdout, "profile %s: %s was not marked\n", args[0], s)
	}
	if len(r.Left) == 0 {
		fmt.Fprintf(stdout, "profile %s: no scripted sites are marked\n", args[0])
	} else {
		fmt.Fprintf(stdout, "profile %s: still marked: %s\n", args[0], strings.Join(r.Left, ", "))
	}
	return 0
}

// isSecretSitesCommand reports `profile secret-sites …`, an operator command like unmark.
func isSecretSitesCommand(args []string) bool {
	return len(args) >= 2 && args[0] == "profile" && args[1] == "secret-sites"
}

// runSecretSites lists the sites a secret was typed on in sessions of a kept profile, where
// script stays refused in its later sessions (`profile secret-sites PROFILE`), or clears some of
// them (`profile secret-sites PROFILE --clear SITE…`, SITE may be *). The profile must not be in
// use.
func runSecretSites(args []string, dirs func() (config.Dirs, error), stdout, stderr io.Writer) int {
	usage := func() {
		fmt.Fprintln(stderr, "usage: reya-browser profile secret-sites PROFILE [--clear SITE…] (SITE may be * for every site)")
		fmt.Fprintln(stderr, "Lists the sites a secret was typed on in sessions of the profile: scripts (eval) stay refused there in its")
		fmt.Fprintln(stderr, "later sessions, since the site's storage may still hold the value. --clear forgets sites; clear one only")
		fmt.Fprintln(stderr, "after its stored data is gone (sign out, or delete the site's data), or if you accept the risk.")
	}
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		usage()
		return 0
	}
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		usage()
		return 2
	}
	name, rest := args[0], args[1:]
	clear := false
	if len(rest) > 0 {
		if rest[0] != "--clear" || len(rest) < 2 {
			usage()
			return 2
		}
		clear, rest = true, rest[1:]
		for _, s := range rest {
			if err := runtime.CheckSite(s); err != nil {
				fmt.Fprintln(stderr, "reya-browser:", err)
				usage()
				return 2
			}
		}
	}
	d, err := dirs()
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		return 1
	}
	store, err := profile.Open(profile.Options{Root: filepath.Join(d.Data, "profiles")})
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		return 1
	}
	inUse := func() {
		if store.InUseBy(name) != "" {
			fmt.Fprintln(stderr, "Close the sessions on this profile (or stop the background service) first.")
		}
	}
	if !clear {
		sites, err := runtime.ListSecretSites(store, name)
		if err != nil {
			fmt.Fprintln(stderr, "reya-browser:", err)
			inUse()
			return 1
		}
		if len(sites) == 0 {
			fmt.Fprintf(stdout, "profile %s: no secret sites\n", name)
		} else {
			fmt.Fprintf(stdout, "profile %s: secret sites: %s\n", name, strings.Join(sites, ", "))
		}
		return 0
	}
	r, err := runtime.ClearSecretSites(store, name, rest...)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		inUse()
		return 1
	}
	if r.Replaced != "" {
		fmt.Fprintf(stdout, "profile %s: %s; replaced it with an empty one\n", name, r.Replaced)
	}
	if len(r.Cleared) > 0 {
		fmt.Fprintf(stdout, "profile %s: cleared: %s\n", name, strings.Join(r.Cleared, ", "))
	}
	for _, s := range r.NotMarked {
		fmt.Fprintf(stdout, "profile %s: %s was not listed\n", name, s)
	}
	if len(r.Left) == 0 {
		fmt.Fprintf(stdout, "profile %s: no secret sites\n", name)
	} else {
		fmt.Fprintf(stdout, "profile %s: secret sites: %s\n", name, strings.Join(r.Left, ", "))
	}
	return 0
}

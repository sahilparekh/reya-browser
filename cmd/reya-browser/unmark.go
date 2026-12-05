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

// Command reya-browser is a lightweight, stealthy, multi-session browser for AI agents.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/reya-ai/reya-browser/internal/config"
)

// Set by the release build via -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return 0
	}
	switch args[0] {
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "reya-browser %s (commit %s, built %s)\n", version, commit, date)
		return 0
	case "help", "--help", "-h":
		usage(stdout)
		return 0
	case "paths":
		d, err := config.ResolveDirs()
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		fmt.Fprintf(stdout, "data    %s\nconfig  %s\ncache   %s\nrun     %s\nlogs    %s\n",
			d.Data, d.ConfigFile(), d.Cache, d.Run, d.Logs)
		return 0
	default:
		fmt.Fprintf(stderr, "reya-browser: %q is not implemented yet (pre-alpha)\n", args[0])
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `reya-browser: a lightweight, stealthy, multi-session browser for AI agents (pre-alpha)

Usage:
  reya-browser <command>

Commands:
  version   print version information
  paths     print data, config, cache, run and log directories
  help      show this help
`)
}

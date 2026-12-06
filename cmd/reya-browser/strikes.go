package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// isStrikesCommand reports `secret strikes` and `secret unlock …`: operator commands that read
// and clear the strike counts in the data directory. No tool an agent can call does either.
func isStrikesCommand(args []string) bool {
	return len(args) >= 2 && args[0] == "secret" && (args[1] == "strikes" || args[1] == "unlock")
}

// runStrikes lists the strikes recorded against secrets (`secret strikes`) or clears those of
// one secret or of all (`secret unlock NAME`, `secret unlock '*'`). A strike is recorded when
// a secret's whole value is found outside the secret's own sites or in the arguments of a tool
// call; at secrets.guess_limit strikes the secret is locked until it is cleared here. The
// counts are a file in the data directory, shared with a running service.
func runStrikes(args []string, dirs func() (config.Dirs, error), load func() (config.Config, error), stdout, stderr io.Writer) int {
	usage := func() {
		fmt.Fprintln(stderr, "usage: reya-browser secret strikes")
		fmt.Fprintln(stderr, "       reya-browser secret unlock NAME   (NAME may be * for every secret)")
		fmt.Fprintln(stderr, "A strike is recorded when a secret's whole value is found outside the secret's own sites, or in what an agent")
		fmt.Fprintln(stderr, "sent in a tool call. At secrets.guess_limit strikes the secret is locked: it is typed nowhere until unlocked.")
		fmt.Fprintln(stderr, "`reya-browser secret log` shows each strike. Before unlocking a short secret, consider replacing its value.")
		fmt.Fprintln(stderr, "Exit codes: 0 done, 1 failed, 2 usage error.")
	}
	if len(args) > 2 && (args[2] == "-h" || args[2] == "--help") {
		usage()
		return 0
	}
	d, err := dirs()
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser:", err)
		return 1
	}
	st := secretlog.OpenStrikes(d.Data)
	limit := 0
	if load != nil {
		if cfg, err := load(); err == nil {
			limit = cfg.Secrets.GuessLimit
		}
	}
	switch args[1] {
	case "strikes":
		if len(args) != 2 {
			usage()
			return 2
		}
		ls, err := st.List()
		if err != nil {
			fmt.Fprintln(stderr, "reya-browser:", err)
			fmt.Fprintln(stderr, "The counts cannot be read, so every secret is locked. `reya-browser secret unlock '*'` starts them again.")
			return 1
		}
		if len(ls) == 0 {
			fmt.Fprintln(stdout, "no strikes")
			return 0
		}
		for _, c := range ls {
			state := ""
			if limit > 0 && c.Count >= limit {
				state = "  LOCKED"
			}
			fmt.Fprintf(stdout, "%s  %d strike(s), last %s (%s)%s\n", c.Name, c.Count, c.Last.Local().Format("2006-01-02 15:04:05"), c.Where, state)
		}
		if limit > 0 {
			fmt.Fprintf(stdout, "a secret is locked at %d strikes (secrets.guess_limit)\n", limit)
		} else {
			fmt.Fprintln(stdout, "secrets.guess_limit is 0: nothing locks")
		}
		return 0
	case "unlock":
		if len(args) != 3 || strings.HasPrefix(args[2], "-") {
			usage()
			return 2
		}
		name := args[2]
		if name != "*" {
			n, err := vault.NormalizeName(name)
			if err != nil {
				fmt.Fprintln(stderr, "reya-browser:", err)
				return 2
			}
			name = n
		}
		cleared, err := st.Clear(name)
		if err != nil {
			fmt.Fprintln(stderr, "reya-browser:", err)
			return 1
		}
		if len(cleared) == 0 {
			fmt.Fprintln(stdout, "no strikes to clear")
			return 0
		}
		if lg, err := secretlog.Open(d.Logs, secretlog.Options{}); err == nil {
			for _, n := range cleared {
				_ = lg.Append(secretlog.Entry{Time: time.Now(), Action: secretlog.ActionUnlocked, Name: n, Detail: "an operator cleared its strikes"})
			}
		}
		fmt.Fprintln(stdout, "cleared: "+strings.Join(cleared, ", "))
		return 0
	}
	usage()
	return 2
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

const dashboardUsage = `Usage: reya-browser dashboard [SESSION] [--open] [--signout]

Let this machine's browser into the background service's dashboard: the sessions, the live
view of a session (watch it, take it over, hand it back), agents' secret requests and the vault.

The command makes a sign-in link that works once, for two minutes. With --open it opens the
link in your default browser; otherwise it prints it, and only to a terminal. With SESSION the
dashboard opens on that session. Agents cannot make such a link: it takes the operator token.

--signout signs every browser out of the dashboard (restarting the service does too).

Exit codes: 0 done, 1 refused or failed, 2 usage error, 3 the service is not running.

Flags:
`

// Seams for tests.
var (
	// stdoutIsTerminal reports whether the sign-in link may be printed.
	stdoutIsTerminal = func() bool { return isTerminal(os.Stdout) }
	// openBrowser opens a URL in the user's default browser.
	openBrowser = openURL
)

func runDashboard(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dashboard", flag.ContinueOnError)
	fs.SetOutput(stderr)
	open := fs.Bool("open", false, "open the sign-in link in your default browser instead of printing it")
	signout := fs.Bool("signout", false, "sign every browser out of the dashboard")
	fs.Usage = func() {
		fmt.Fprint(stderr, dashboardUsage)
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return usageCode(err)
	}
	if len(pos) > 1 || (*signout && (len(pos) > 0 || *open)) {
		fs.Usage()
		return hitlExitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if *signout {
		r, code := operatorCall(ctx, "dashboard", http.MethodPost, "/v1/dashboard/signout", nil, stderr)
		if r == nil || code != 0 {
			return code
		}
		var d struct {
			SignedOut int `json:"signed_out"`
		}
		_ = json.Unmarshal(r.Data.(json.RawMessage), &d)
		fmt.Fprintf(stdout, "signed %d browser(s) out of the dashboard\n", d.SignedOut)
		return 0
	}
	if !*open && !stdoutIsTerminal() {
		// The link lets whoever reads it into the dashboard: it goes to a person's terminal or
		// browser, never into a pipe a program reads.
		fmt.Fprintln(stderr, "reya-browser dashboard: the sign-in link is printed only to a terminal; use --open to open it in your browser")
		return hitlExitFailed
	}
	body := []byte("{}")
	if len(pos) == 1 {
		body, _ = json.Marshal(map[string]string{"session": pos[0]})
	}
	r, code := operatorCall(ctx, "dashboard", http.MethodPost, "/v1/dashboard/login", body, stderr)
	if r == nil || code != 0 {
		return code
	}
	var d struct {
		URL      string `json:"url"`
		ExpiresS int    `json:"expires_s"`
	}
	if err := json.Unmarshal(r.Data.(json.RawMessage), &d); err != nil || d.URL == "" {
		fmt.Fprintln(stderr, "reya-browser dashboard: the service sent no link")
		return hitlExitFailed
	}
	if *open {
		if err := openBrowser(d.URL); err != nil {
			fmt.Fprintf(stderr, "reya-browser dashboard: the browser could not be opened: %v\n", err)
			return hitlExitFailed
		}
		fmt.Fprintln(stdout, "opened the dashboard in your browser")
		return 0
	}
	fmt.Fprintf(stdout, "%s\n(works once, for %ds; open it in your browser on this machine)\n", d.URL, d.ExpiresS)
	return 0
}

// openURL opens u in the default browser. The address is passed as one argument, never
// through a shell.
func openURL(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "linux":
		cmd = exec.Command("xdg-open", u)
	default:
		return errors.New("opening a browser is not supported on this system; run without --open on a terminal")
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

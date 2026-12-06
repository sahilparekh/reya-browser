package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/hitl"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// The commands of the person at this machine: pause, resume, take over and hand back a session
// of the background service; sign a profile in; check a profile's sign-in offline; answer an
// agent's secret request; read the secret-use log. None of them is an agent tool: the service
// commands use the operator token, the others work on local files.

// Exit codes of these commands.
const (
	hitlExitFailed     = 1
	hitlExitUsage      = 2
	hitlExitNotRunning = 3 // the background service does not run
	hitlExitNotSigned  = 3 // profile check: expired or absent
	hitlExitTimeout    = 4 // login: the time ran out
)

// isHITLCommand reports a command line of one of these commands.
func isHITLCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == "login" {
		return true
	}
	if len(args) < 2 {
		return false
	}
	switch args[0] {
	case "session":
		switch args[1] {
		case "pause", "resume", "takeover", "handback":
			return true
		}
	case "profile":
		return args[1] == "check"
	case "secret":
		return args[1] == "provide" || args[1] == "log"
	}
	return false
}

func runHITL(args []string, stdout, stderr io.Writer) int {
	switch {
	case args[0] == "login":
		return runLogin(args[1:], stdout, stderr)
	case args[0] == "session":
		return runPauseCommand(args[1], args[2:], stdout, stderr)
	case args[0] == "profile":
		return runProfileCheck(args[2:], config.ResolveDirs, stdout, stderr)
	case args[1] == "provide":
		return runSecretProvide(args[2:], os.Stdin, stdout, stderr)
	default:
		return runSecretLog(args[2:], config.ResolveDirs, stdout, stderr)
	}
}

// parseInterleaved parses flags that may come before, between or after the positional words.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// ---- operator calls to the background service ----

// operatorCall sends one operator request to the service of this directory and decodes its
// envelope. The body, which may hold a secret value, is wiped by the caller.
func operatorCall(ctx context.Context, cmd, method, path string, body []byte, stderr io.Writer) (*tools.Result, int) {
	loaded, dirs, code := loadForService(cmd, stderr)
	if code != 0 {
		return nil, hitlExitFailed
	}
	c := newController(loaded.Config, dirs)
	if !c.running() {
		fmt.Fprintf(stderr, "reya-browser %s: the background service is not running; start it with `reya-browser start`\n", cmd)
		return nil, hitlExitNotRunning
	}
	tok, err := tokenFor(c.cfg.Server.OperatorToken, c.paths.OperatorTokenFile, "server.operator_token_file", false, false)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return nil, hitlExitFailed
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	hr, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, rd)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return nil, hitlExitFailed
	}
	hr.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	hc := *c.hc
	hc.Timeout = 0 // a takeover may wait for a running call to stop; ctx bounds it
	res, err := hc.Do(hr)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: the service did not answer: %v\n", cmd, err)
		return nil, hitlExitFailed
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	var env struct {
		OK      bool            `json:"ok"`
		Session string          `json:"session"`
		Data    json.RawMessage `json:"data"`
		Text    string          `json:"text"`
		Error   *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: the service answered %s\n", cmd, res.Status)
		return nil, hitlExitFailed
	}
	r := &tools.Result{OK: env.OK, Session: env.Session, Data: env.Data, Text: env.Text}
	if env.Error != nil {
		r.Error = action.New(action.Code(env.Error.Code), env.Error.Message, env.Error.Hint)
		fmt.Fprintf(stderr, "reya-browser %s: %s: %s\n", cmd, env.Error.Code, env.Error.Message)
		if env.Error.Hint != "" {
			fmt.Fprintln(stderr, env.Error.Hint)
		}
		return r, hitlExitFailed
	}
	return r, 0
}

// ---- session pause | resume | takeover | handback ----

func runPauseCommand(verb string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("session "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var reason *string
	var private *bool
	if verb == "pause" || verb == "takeover" {
		reason = fs.String("reason", "", "what the agent is told")
		if verb == "pause" {
			private = fs.Bool("private", false, "hide the page from the agent too (no snapshots, reads or screenshots)")
		}
	}
	jsonOut := fs.Bool("json", false, "print the answer as JSON")
	fs.Usage = func() {
		fmt.Fprintf(stderr, `Usage: reya-browser session %s SESSION [flags]

pause     stop the agent driving a session: its running call is stopped, the next ones are
          refused until you resume; it can still read the page unless --private.
resume    end a pause (yours, an automatic one, or the agent's).
takeover  pause the session and bring its browser window to the front, for you to work in.
handback  end the takeover: the agent carries on.

These talk to the background service with the operator token.

Exit codes: 0 done, 1 refused or failed, 2 usage error, 3 the service is not running.

Flags:
`, verb)
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return usageCode(err)
	}
	if len(pos) != 1 {
		fs.Usage()
		return hitlExitUsage
	}
	var body []byte
	if reason != nil {
		m := map[string]any{"reason": *reason}
		if private != nil && *private {
			m["private"] = true
		}
		body, _ = json.Marshal(m)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r, code := operatorCall(ctx, "session "+verb, http.MethodPost, "/v1/sessions/"+url.PathEscape(pos[0])+"/"+verb, body, stderr)
	if r == nil || code != 0 {
		return code
	}
	if *jsonOut {
		fmt.Fprintln(stdout, string(r.Data.(json.RawMessage)))
		return 0
	}
	var d struct {
		Paused  *session.PauseInfo `json:"paused"`
		Resumed *session.PauseInfo `json:"resumed"`
	}
	_ = json.Unmarshal(r.Data.(json.RawMessage), &d)
	switch {
	case d.Paused != nil:
		fmt.Fprintf(stdout, "session %s is paused (%s, %s): %s\n", pos[0], d.Paused.ID, d.Paused.Kind, oneLine(d.Paused.Reason, 200))
		switch d.Paused.Person {
		case session.PersonInControl:
			fmt.Fprintln(stdout, "A person is in control of it in the dashboard's live view.")
		case session.PersonAway:
			fmt.Fprintln(stdout, "A person took it over in the dashboard's live view; nobody is in control now.")
		}
		if verb == "takeover" {
			fmt.Fprintf(stdout, "The window is in front. Hand it back with `reya-browser session handback %s`.\n", pos[0])
		} else {
			fmt.Fprintf(stdout, "Resume it with `reya-browser session resume %s`.\n", pos[0])
		}
	case d.Resumed != nil:
		fmt.Fprintf(stdout, "session %s is resumed after %ds\n", pos[0], d.Resumed.AgeS)
	default:
		fmt.Fprintln(stdout, "done")
	}
	return 0
}

// ---- login ----

const loginUsage = `Usage: reya-browser login PROFILE URL [--until CONDITION] [--timeout 10m]

Open URL in a browser window on PROFILE (made when missing) for you to sign in. The command
ends once the condition holds and closes the browser, leaving the profile signed in for the
sessions that use it later. It runs its own browser, so the profile must not be in use.

CONDITION is one of url_contains:TEXT, url_matches:REGEXP, title_contains:TEXT or
cookie:NAME[@SITE]; without it the command ends when the window leaves the sign-in page.

Exit codes: 0 signed in, 1 failed, 2 usage error, 4 the time ran out.

Flags:
`

func runLogin(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	until := fs.String("until", "", "when you are signed in (see above)")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to wait for you")
	fs.Usage = func() {
		fmt.Fprint(stderr, loginUsage)
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return usageCode(err)
	}
	if len(pos) != 2 {
		fs.Usage()
		return hitlExitUsage
	}
	prof, target := pos[0], pos[1]
	if u, err := url.Parse(target); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		fmt.Fprintf(stderr, "reya-browser login: %q is not an http(s) address\n", target)
		return hitlExitUsage
	}
	if _, err := hitl.ParseUntil(*until, target); err != nil {
		fmt.Fprintln(stderr, "reya-browser login:", err)
		return hitlExitUsage
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "reya-browser login: --timeout must be positive")
		return hitlExitUsage
	}
	loaded, err := config.LoadDefault(config.Flag{Key: "browser.headless", Value: "false", Name: "--headed"})
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser login:", err)
		return hitlExitUsage
	}
	dirs, err := config.ResolveDirs()
	if err == nil {
		err = dirs.Ensure()
	}
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser login:", err)
		return hitlExitFailed
	}
	level := slog.LevelWarn
	if v, _ := strconv.ParseBool(os.Getenv(config.VerboseEnv)); v {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return loginWith(ctx, mcpSetup{Config: loaded.Config, Dirs: dirs, Log: log}, loginArgs{
		Profile: prof, URL: target, Until: *until, Timeout: *timeout}, stdout, stderr)
}

type loginArgs struct {
	Profile, URL, Until string
	Timeout             time.Duration
	// Headless runs the browser without a window (tests only: a person needs the window).
	Headless bool
}

// loginWith runs the sign-in on an engine of its own.
func loginWith(ctx context.Context, s mcpSetup, la loginArgs, stdout, stderr io.Writer) int {
	ro := runtime.Options{Config: s.Config, Dirs: s.Dirs, Version: version, Logger: s.Log}
	if s.Runtime != nil {
		s.Runtime(&ro)
	}
	svc, err := runtime.New(ctx, ro)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser login: the browser service could not start:", err)
		return hitlExitFailed
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Close(cctx) // closing the session writes the profile's cookies to disk
	}()
	fail := func(err error) int {
		fmt.Fprintln(stderr, "reya-browser login:", svc.Mask(err.Error()))
		if action.CodeOf(err) == hitl.CodeLoginTimeout {
			return hitlExitTimeout
		}
		return hitlExitFailed
	}
	if _, err := svc.Profiles().Get(la.Profile); action.CodeOf(err) == profile.CodeNotFound {
		if _, err := svc.Profiles().Create(la.Profile, profile.CreateOptions{}); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stderr, "made profile %s\n", la.Profile)
	} else if err != nil {
		return fail(err)
	}
	ag := agent.New(svc)
	caller := session.Caller{Owner: "cli:" + strconv.Itoa(os.Getpid()), PID: os.Getpid()}
	reg, err := ag.Registry()
	if err != nil {
		return fail(err)
	}
	create, _ := json.Marshal(map[string]any{"action": "create", "name": "login", "profile": la.Profile, "headless": la.Headless})
	if r := reg.Invoke(agent.WithCaller(ctx, caller), &tools.Call{Tool: "session", Args: create, Owner: caller.Owner}); r.IsError() {
		if r.Error != nil {
			return fail(r.Error)
		}
		return fail(errors.New("the session could not start"))
	}
	res, err := ag.Login(ctx, caller, agent.LoginOptions{Session: "login", URL: la.URL, Until: la.Until, Timeout: la.Timeout,
		Reason: "sign in, then leave the window as it is",
		OnPaused: func(_ string, info session.PauseInfo) {
			fmt.Fprintf(stderr, "Sign in in the browser window. %s\n", svc.Mask(info.Reason))
		}})
	if err != nil {
		return fail(err)
	}
	how := fmt.Sprintf("after %ds", res.WaitedS)
	if res.Already {
		how = "already"
	}
	fmt.Fprintf(stdout, "signed in (%s, %s) on %s; profile %s keeps it\n", res.Matched, how, res.URL, la.Profile)
	return 0
}

// ---- profile check ----

const profileCheckUsage = `Usage: reya-browser profile check PROFILE SITE [--cookie NAME]… [--json]

Tell whether PROFILE is still signed in to SITE, from its cookie database alone: no browser
starts and no cookie value is read (names, flags and expiry only). The profile must not be in
use.

With --cookie (or sign-in cookies kept in the profile's metadata for the site) the answer is
exact: live when every named cookie is there and unexpired, expired when one is only there
expired, absent when one is missing. Without names it is a guess, and says "probably": the site
is probably live when it has an unexpired persistent cookie that is both HttpOnly and Secure
(as sign-in cookies are set), not counting the cookies of bot managers and load balancers;
probably expired when such cookies are there only expired; absent otherwise.

Exit codes: 0 live, 1 could not check (unreadable, in use, error), 2 usage error,
3 expired or absent.

Flags:
`

func runProfileCheck(args []string, dirsOf func() (config.Dirs, error), stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("profile check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cookies []string
	fs.Func("cookie", "a sign-in cookie name (repeatable, or comma-separated)", func(s string) error {
		for _, n := range strings.Split(s, ",") {
			if n = strings.TrimSpace(n); n != "" {
				cookies = append(cookies, n)
			}
		}
		return nil
	})
	jsonOut := fs.Bool("json", false, "print the answer as JSON")
	fs.Usage = func() {
		fmt.Fprint(stderr, profileCheckUsage)
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return usageCode(err)
	}
	if len(pos) != 2 {
		fs.Usage()
		return hitlExitUsage
	}
	d, err := dirsOf()
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser profile check:", err)
		return hitlExitFailed
	}
	store, err := profile.Open(profile.Options{Root: filepath.Join(d.Data, "profiles")})
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser profile check:", err)
		return hitlExitFailed
	}
	res, err := hitl.CheckProfile(context.Background(), store, hitl.CheckOptions{Profile: pos[0], Site: pos[1], Cookies: cookies})
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser profile check:", err)
		if action.CodeOf(err) == tools.CodeInvalidParams {
			return hitlExitUsage
		}
		return hitlExitFailed
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Fprintln(stdout, string(b))
	} else {
		fmt.Fprintln(stdout, res.Summary())
		for _, c := range res.Cookies {
			exp := "session cookie"
			if !c.Expires.IsZero() {
				exp = "expires " + c.Expires.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(stdout, "  %-28s %-8s %s\n", c.Name, c.Status, exp)
		}
	}
	switch res.Status {
	case hitl.StatusLive:
		return 0
	case hitl.StatusUnreadable:
		return hitlExitFailed
	}
	return hitlExitNotSigned
}

// ---- secret provide ----

const provideUsage = `Usage: reya-browser secret provide [SESSION NAME] [--domains SITE,…] [--stdin]

Answer an agent's request for a secret. Without arguments it lists the open requests. With a
session and a name it shows the request and asks for the value without echo (or reads it from
stdin with --stdin); the value is handed to the session (host secrets) or stored in the vault.
It is usable only on the sites you confirm: a requested site that is exactly the https origin of
the page the session showed when the request was made is taken, each other one is shown with a
warning and asked about (without a terminal it is left out unless --domains names it). If the
session's page has moved since, you are told where to. --domains replaces the requested sites altogether. A name that
exists already is refused: change existing secrets with the secret commands. The agent is only told the secret was
provided; it never sees the value.

The purpose and sites of a request were written by the agent: check them against the page the
session shows before you answer.

Exit codes: 0 provided (or listed), 1 refused or failed, 2 usage error, 3 the service is not
running.

Flags:
`

func runSecretProvide(args []string, stdin *os.File, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("secret provide", flag.ContinueOnError)
	fs.SetOutput(stderr)
	domains := fs.String("domains", "", "comma-separated sites the value may be typed on (default: the requested sites)")
	fromStdin := fs.Bool("stdin", false, "read the value from stdin instead of prompting")
	fs.Usage = func() {
		fmt.Fprint(stderr, provideUsage)
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return usageCode(err)
	}
	if len(pos) != 0 && len(pos) != 2 {
		// A stray word may be the value itself: never print it back.
		fmt.Fprintln(stderr, "reya-browser secret provide: give a session and a secret name, or nothing to list the requests; the value is never taken as an argument")
		return hitlExitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	r, code := operatorCall(lctx, "secret provide", http.MethodGet, "/v1/secrets/requests", nil, stderr)
	cancel()
	if r == nil || code != 0 {
		return code
	}
	var d struct {
		Requests []runtime.SecretRequest `json:"requests"`
	}
	_ = json.Unmarshal(r.Data.(json.RawMessage), &d)
	if len(pos) == 0 {
		if len(d.Requests) == 0 {
			fmt.Fprintln(stdout, "no open secret requests")
			return 0
		}
		for _, q := range d.Requests {
			fmt.Fprintf(stdout, "%s  session %s  %s  (agent's purpose: %s)\n", q.ID, safeText(q.Session, 60), q.Name, safeQuote(q.Purpose, 120))
		}
		fmt.Fprintln(stdout, "Answer one with `reya-browser secret provide SESSION NAME`.")
		return 0
	}
	var req *runtime.SecretRequest
	for i, q := range d.Requests {
		if (q.Session == pos[0] || q.SessionID == pos[0]) && strings.EqualFold(q.Name, pos[1]) {
			req = &d.Requests[i]
			break
		}
	}
	if req == nil {
		fmt.Fprintf(stderr, "reya-browser secret provide: no open request for %s in session %s; run `reya-browser secret provide` to list them\n",
			safeText(pos[1], 80), safeText(pos[0], 80))
		return hitlExitFailed
	}
	own, extra := splitBySite(req.Sites, req.OwnSites)
	printRequest(stderr, *req, own)
	interactive := !*fromStdin && isTerminal(stdin)
	var sites []string
	if *domains != "" {
		// The person named the sites themselves.
		sites = splitList(*domains)
		fmt.Fprintf(stderr, "  You named the sites: %s\n", safeText(strings.Join(sites, ", "), 300))
	} else {
		sites = own
		for _, d := range extra {
			fmt.Fprintf(stderr, "  WARNING: %s is not exactly the https origin of the page the session shows (%s).\n",
				safeQuote(d, 200), safeText(cmp.Or(req.PageOrigin, req.PageSite, "no web page"), 120))
			if !interactive {
				fmt.Fprintf(stderr, "  %s is left out; name it with --domains to allow it.\n", safeQuote(d, 200))
				continue
			}
			fmt.Fprintf(stderr, "  Allow %s too? [y/N] ", safeQuote(d, 200))
			line, _ := readLine(stdin)
			if a := strings.ToLower(strings.TrimSpace(line)); a == "y" || a == "yes" {
				sites = append(sites, d)
			}
		}
	}
	if len(sites) == 0 {
		fmt.Fprintln(stderr, "reya-browser secret provide: no site is confirmed for the value; name the sites with --domains")
		return hitlExitFailed
	}
	fmt.Fprintf(stderr, "  The value will be usable on: %s\n", safeText(strings.Join(sites, ", "), 300))
	value, err := readValue(stdin, *fromStdin, req.Name, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser secret provide:", err)
		return hitlExitFailed
	}
	defer clear(value)
	if len(value) == 0 {
		fmt.Fprintln(stderr, "reya-browser secret provide: the value is empty")
		return hitlExitFailed
	}
	body := provideBody(value, sites)
	defer clear(body)
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, code = operatorCall(pctx, "secret provide", http.MethodPost, "/v1/secrets/requests/"+url.PathEscape(req.ID), body, stderr)
	if r == nil || code != 0 {
		return code
	}
	var a struct {
		Name  string `json:"name"`
		Store string `json:"store"`
	}
	_ = json.Unmarshal(r.Data.(json.RawMessage), &a)
	where := "handed to the session"
	if a.Store == "vault" {
		where = "stored in the vault"
	}
	fmt.Fprintf(stdout, "%s provided (%s) for %s\n", a.Name, where, strings.Join(sites, ", "))
	return 0
}

// printRequest shows a request, marking what the agent wrote as the agent's words.
func printRequest(w io.Writer, q runtime.SecretRequest, sites []string) {
	fmt.Fprintf(w, "Secret request %s: an agent (%s) asks for %s in session %s.\n", q.ID, safeText(q.Agent, 60), q.Name, safeText(q.Session, 60))
	fmt.Fprintln(w, "  Written by the agent, unverified:")
	fmt.Fprintf(w, "    purpose: %s\n", safeQuote(q.Purpose, 300))
	fmt.Fprintf(w, "    sites:   %s\n", safeText(strings.Join(q.Sites, ", "), 300))
	page := cmp.Or(q.PageOrigin, q.PageSite)
	if page == "" {
		page = "(no web page)"
	}
	fmt.Fprintf(w, "  The session's page was on: %s (when the request was made)\n", safeText(page, 120))
	if q.PageMoved {
		fmt.Fprintf(w, "  WARNING: the session's page has moved since, to %s. The agent may have taken it elsewhere:\n",
			safeText(cmp.Or(q.CurrentOrigin, "no web page"), 120))
		fmt.Fprintln(w, "  check what the session shows before you answer.")
	}
	if !q.SitesMatchPage {
		fmt.Fprintln(w, "  WARNING: the agent named sites other than the page's own https origin (another host, a wildcard,")
		fmt.Fprintln(w, "  plain http or another port). A page can ask an agent to fetch a secret: allow only sites you expect.")
	}
	fmt.Fprintf(w, "  The page's own origin among them: %s\n", safeText(cmp.Or(strings.Join(sites, ", "), "none"), 300))
}

// splitBySite parts the requested sites into those the service found to be exactly the page's
// own https origin (own, from the request) and the others, which need the person's confirmation.
func splitBySite(sites, own []string) (mine, extra []string) {
	for _, d := range sites {
		if slices.Contains(own, d) {
			mine = append(mine, d)
		} else {
			extra = append(extra, d)
		}
	}
	return mine, extra
}

// provideBody builds {"value": …, "domains": […]} without a string copy of the value, so the
// caller can wipe it.
func provideBody(value []byte, domains []string) []byte {
	b := []byte(`{"value":"`)
	for _, r := range string(value) { // the range reads the bytes in place
		switch {
		case r == '"' || r == '\\':
			b = append(b, '\\', byte(r))
		case r < 0x20 || r == utf8.RuneError:
			b = append(b, fmt.Sprintf(`\u%04x`, r)...)
		default:
			b = utf8.AppendRune(b, r)
		}
	}
	ds, _ := json.Marshal(domains)
	b = append(b, `","domains":`...)
	b = append(b, ds...)
	return append(b, '}')
}

// safeText makes text from the service one line without terminal control characters.
func safeText(s string, n int) string {
	return oneLine(s, n)
}

func safeQuote(s string, n int) string { return strconv.Quote(oneLine(s, n)) }

func oneLine(s string, n int) string {
	// Control characters, line and paragraph separators and every invisible format character
	// (bidirectional marks and overrides, zero-width joiners, LRM/RLM/ALM …) become spaces.
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029 {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

func readLine(f *os.File) (string, error) {
	var b []byte
	one := make([]byte, 1)
	for len(b) < 256 {
		n, err := f.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				break
			}
			b = append(b, one[0])
		}
		if err != nil {
			return string(b), err
		}
	}
	return string(b), nil
}

// ---- secret log ----

func runSecretLog(args []string, dirsOf func() (config.Dirs, error), stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("secret log", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "print one JSON object per line")
	limit := fs.Int("limit", 0, "show only the last N entries (0: all)")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: reya-browser secret log [--json] [--limit N]

Show the secret-use log: which secret (by name, never its value) was used, refused, requested
or provided, in which session, on which site, and when. Oldest first.

Flags:
`)
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return usageCode(err)
	}
	if len(pos) > 0 {
		fs.Usage()
		return hitlExitUsage
	}
	d, err := dirsOf()
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser secret log:", err)
		return hitlExitFailed
	}
	es, skipped, err := secretlog.Read(d.Logs, 0)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser secret log:", err)
		return hitlExitFailed
	}
	if *limit > 0 && len(es) > *limit {
		es = es[len(es)-*limit:]
	}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		for _, e := range es {
			_ = enc.Encode(e)
		}
	} else {
		if len(es) == 0 {
			fmt.Fprintln(stdout, "the secret-use log is empty")
		}
		for _, e := range es {
			fmt.Fprintf(stdout, "%s  %-15s %-20s session=%s site=%s %s\n", e.Time.Local().Format("2006-01-02 15:04:05"),
				e.Action, oneLine(e.Name, 80), oneLine(e.Session, 60), oneLine(e.Site, 120), oneLine(e.Detail, 120))
		}
	}
	if skipped > 0 {
		fmt.Fprintf(stderr, "%d line(s) could not be read\n", skipped)
	}
	return 0
}

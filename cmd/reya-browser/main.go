// Command reya-browser is a lightweight, stealthy, multi-session browser for AI agents.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/sahilparekh/reya-browser/internal/cli"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/rrweb"
	"github.com/sahilparekh/reya-browser/internal/selfupdate"
	"github.com/sahilparekh/reya-browser/internal/stealth/geo"
)

// Set by the release build via -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	// Windows: remove binaries an earlier update moved aside and that no process runs any more.
	if exe, err := os.Executable(); err == nil {
		selfupdate.CleanupOld(exe)
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// simpleUsage is the -h text of the commands that take no flags.
var simpleUsage = map[string]string{
	"version":  "Usage: reya-browser version\n\nPrint the version, commit and build date.\n",
	"paths":    "Usage: reya-browser paths\n\nPrint the data, config, cache, run and log directories.\n",
	"licenses": "Usage: reya-browser licenses\n\nPrint the notices of the data and code the program bundles.\n",
	"licences": "Usage: reya-browser licenses\n\nPrint the notices of the data and code the program bundles.\n",
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return 0
	}
	if u, ok := simpleUsage[args[0]]; ok && helpRequested(args[1:]) {
		fmt.Fprint(stdout, u)
		return 0
	}
	switch args[0] {
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "reya-browser %s (commit %s, built %s)\n", version, commit, date)
		return 0
	case "help", "--help", "-h":
		usage(stdout)
		return 0
	case "mcp":
		return runMCP(args[1:], os.Stdin, stdout, stderr)
	case "setup":
		return runSetup(args[1:], defaultSetupEnv(), stdout, stderr)
	case "daemon":
		return runDaemon(args[1:], stdout, stderr)
	case "start":
		return runStart(args[1:], stdout, stderr)
	case "stop":
		return runStop(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "service":
		return runService(args[1:], defaultServiceEnv(), stdout, stderr)
	case "doctor":
		return runDoctor(args[1:], defaultDoctorEnv(), stdout, stderr)
	case "update":
		return runUpdate(args[1:], defaultUpdateEnv(), stdout, stderr)
	case "dashboard":
		return runDashboard(args[1:], stdout, stderr)
	case "key", "keys":
		return runKey(args[1:], stdout, stderr)
	case "webhook", "webhooks":
		return runWebhook(args[1:], stdout, stderr)
	case "node", "nodes":
		return runNode(args[1:], stdout, stderr)
	case "trace":
		return runTrace(args[1:], stdout, stderr)
	case "replay", "replays":
		return runReplay(args[1:], stdout, stderr)
	case "browser":
		return runBrowser(args[1:], defaultBrowserEnv(), stdout, stderr)
	case "licenses", "licences":
		fmt.Fprintln(stdout, geo.Notice)
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, rrweb.Notice)
		fmt.Fprintln(stdout)
		fmt.Fprint(stdout, rrweb.License())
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
		if isCookiesCommand(args) {
			return runCookies(args[2:], cookiesEnv{dirs: config.ResolveDirs}, stdout, stderr)
		}
		if isUnmarkCommand(args) {
			return runUnmark(args[2:], config.ResolveDirs, stdout, stderr)
		}
		if isSecretSitesCommand(args) {
			return runSecretSites(args[2:], config.ResolveDirs, stdout, stderr)
		}
		if isHITLCommand(args) {
			return runHITL(args, stdout, stderr)
		}
		if isStrikesCommand(args) {
			return runStrikes(args, config.ResolveDirs, func() (config.Config, error) {
				l, err := config.LoadDefault()
				if err != nil {
					return config.Config{}, err
				}
				return l.Config, nil
			}, stdout, stderr)
		}
		if isVaultCommand(args) {
			env, err := defaultVaultEnv(stderr)
			if err != nil {
				fmt.Fprintln(stderr, "reya-browser:", err)
				return 1
			}
			return runVault(args, env, stdout, stderr)
		}
		if spec, ok := cli.Lookup(cliTools(), args[0]); ok {
			return runTool(spec, args[1:], os.Stdin, stdout, stderr)
		}
		fmt.Fprintf(stderr, "reya-browser: unknown command %q; run `reya-browser help`\n", args[0])
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `reya-browser: a lightweight, stealthy, multi-session browser for AI agents (pre-alpha)

Usage:
  reya-browser <command> [arguments]
  reya-browser <tool> [positional …] [--flag value …] [--json]

Commands:
  setup     register this program with the MCP clients on this machine (Claude Code, Claude
            Desktop, Codex, Gemini CLI, Cursor, VS Code, Windsurf, Zed, Kiro); --list, --dry-run,
            --remove
  mcp       serve the browser tools over MCP on stdin/stdout
  start     start the background service (HTTP API on a Unix socket and loopback TCP)
  stop      stop the background service, closing its sessions (--force kills it)
  status    show whether the background service runs, where it listens, its sessions
  daemon    run the background service in the foreground
  service install|uninstall|status
            run the background service under launchd (macOS) or systemd --user (Linux)
  dashboard [SESSION] [--open]     sign this machine's browser in to the service's dashboard
                                   (sessions, live view and takeover, secret requests, vault)
  version   print version information
  paths     print data, config, cache, run and log directories
  doctor    check the browser, caches, configuration, vault, profiles and service (--json);
            --stealth runs the built-in detection suite against the browser sessions get
  update [--check] [--version V] [--yes]
            replace this binary with the latest release (checksum verified; package-manager
            installs get their upgrade command); --check only reports
  licenses  print the notices of the data and code the program bundles
  browser install [CHANNEL|VERSION]  download Chrome for Testing into the cache (default stable)
  browser list | prune [--keep N]    list or remove cached Chrome for Testing builds
  secret add NAME --domains SITE   store a secret in the vault (prompts for the value)
  secret remove NAME               delete a secret from the vault
  session pause|resume|takeover|handback SESSION
                                   stop the agent driving a session, or let it carry on;
                                   takeover also brings its window to the front
  login PROFILE URL [--until COND] sign a profile in yourself, in a browser window
  profile check PROFILE SITE [--cookie NAME]…
                                   is the profile still signed in? (offline, no values read)
  secret provide [SESSION NAME]    answer an agent's request for a secret (prompts for it)
  secret log [--json]              show which secrets were used, where and when (never values)
  secret strikes                   show how often a secret's value was found outside its own sites
  secret unlock NAME               clear a secret's strikes, unlocking it (* for every secret)
  profile unmark PROFILE SITE…     clear the marks of sites the agent scripted (* for all)
  profile secret-sites PROFILE [--clear SITE…]
                                   list (or clear) the sites a secret was typed on, where
                                   scripts stay refused in the profile's later sessions
  profile cookies PROFILE [--site HOST] [--name NAME] [--format json|netscape] [--values]
                                   export a kept profile's cookies (values only with --values)
  key create NAME | list | revoke ID | rotate ID | test
                                   API keys for agents on other machines: make one (shown
                                   once), list, revoke or rotate them (reya-browser key help)
  node add NAME | list | test NAME | drain NAME | undrain NAME | remove NAME
                                   place sessions on other reya-browser services (nodes)
  webhook list | secret ID | rotate | test ID
                                   list webhook endpoints, print one's signing secret, replace
                                   the signing key, or send a signed test event
  trace list | log SESSION [--last N] | export SESSION [--out FILE] | dom SESSION [on|off]
                                   the action log of what agents did: list recordings, show
                                   one, write a trace archive (actions, network, screenshots),
                                   or turn a running session's DOM recording on or off
  replay list | show NAME | save SESSION NAME | import FILE | delete NAME | run NAME
                                   replay scripts: a recorded task kept as steps that run
                                   again without a model (reya-browser replay help)
  help      show this help

Tools (reya-browser <tool> --help for flags):
`)
	for _, s := range cliTools().Listed() {
		fmt.Fprintf(w, "  %-10s %s\n", s.Name, s.Description)
	}
	fmt.Fprint(w, `
Without the background service each tool command runs its own browser session, which ends with
the command: put several steps on one page into one batch call.
`)
}

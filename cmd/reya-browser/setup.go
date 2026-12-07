package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/clients"
)

const setupUsage = `Usage: reya-browser setup [--yes] [--dry-run] [--list] [--remove] [--client LIST] [--service] [-- MCP-FLAGS…]

Register this program as the MCP server "reya-browser" with the MCP clients found on this
machine, so they start it themselves: the entry runs the full path of this binary with the
argument mcp, so it works without PATH (desktop apps do not see the shell's PATH).

setup finds the clients, shows what it will change, asks once, then changes only the
reya-browser entry of each client's user settings file. A file is copied to FILE.bak-TIME
beside it before it changes and is replaced atomically; the rest of the file (other servers,
settings, comments) stays as it was. Running setup again changes nothing. An entry of that
name with another command or arguments is shown and replaced. Claude Code is set up with its
own command (claude mcp add --scope user).

Clients: claude-code, claude-desktop, codex, gemini, cursor, vscode (Copilot's
mcp-config.json), vscode-profile and vscode-insiders-profile (the profile mcp.json in VS Code's
or VS Code Insiders' user folder, which VS Code's editor-managed MCP servers use), windsurf,
zed (macOS and Linux), kiro.

Flags:
  --yes            do not ask before changing files (needed without a terminal)
  --dry-run        show what would change and change nothing
  --list           list every client: found or not, set up or not, and its file
  --client LIST    only these clients (comma-separated ids), found or not; a missing file
                   is created
  --remove         take the reya-browser entry out again
  --service        register reya-browser mcp --service: the clients' tool calls run on the
                   background service (start it with reya-browser start), so the dashboard's
                   live view and the session commands reach their sessions

Arguments after -- go after mcp in the entry, for example: setup -- --headless.

Exit codes: 0 done (or nothing to do, or not confirmed), 1 a client could not be set up,
2 usage error.
`

// setupEnv is what setup needs from the system; tests fill it with a temporary home and a fake
// runner for the claude command.
type setupEnv struct {
	clients clients.Env
	// executable is the path of the running binary (os.Executable).
	executable func() (string, error)
	// confirm asks the user; nil means there is no terminal to ask on.
	confirm func(question string) bool
	// tempDirs are directories a binary in which is a temporary build.
	tempDirs []string
}

func defaultSetupEnv() setupEnv {
	home, _ := os.UserHomeDir()
	env := setupEnv{
		clients: clients.Env{
			GOOS: goruntime.GOOS, Home: home, Getenv: os.Getenv, LookPath: exec.LookPath,
			Run: func(ctx context.Context, name string, args ...string) (string, error) {
				out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
				return string(out), err
			},
			Now: time.Now,
		},
		executable: os.Executable,
		tempDirs:   []string{os.TempDir()},
	}
	if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		in := bufio.NewReader(os.Stdin)
		env.confirm = func(q string) bool {
			fmt.Fprint(os.Stdout, q+" [y/N] ")
			line, _ := in.ReadString('\n')
			a := strings.ToLower(strings.TrimSpace(line))
			return a == "y" || a == "yes"
		}
	}
	return env
}

func runSetup(args []string, env setupEnv, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, setupUsage) }
	yes := fs.Bool("yes", false, "do not ask")
	dryRun := fs.Bool("dry-run", false, "change nothing")
	list := fs.Bool("list", false, "list the clients")
	only := fs.String("client", "", "only these clients")
	remove := fs.Bool("remove", false, "remove the entry")
	useService := fs.Bool("service", false, "register mcp --service")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	extra := fs.Args()
	if len(extra) > 0 && (len(args) == len(extra) || args[len(args)-len(extra)-1] != "--") {
		fmt.Fprintf(stderr, "reya-browser setup: unexpected argument %q (put the server's flags after --)\n", extra[0])
		return 2
	}
	if *remove && (len(extra) > 0 || *useService) {
		fmt.Fprintln(stderr, "reya-browser setup: --remove takes no server flags")
		return 2
	}
	if *useService && !slices.Contains(extra, "--service") {
		extra = append([]string{"--service"}, extra...)
	}
	viaService := slices.Contains(extra, "--service")
	var selected []string
	if *only != "" {
		for _, id := range strings.Split(*only, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if !slices.Contains(clients.IDs(), id) {
				fmt.Fprintf(stderr, "reya-browser setup: unknown client %q; the clients are %s\n", id, strings.Join(clients.IDs(), ", "))
				return 2
			}
			selected = append(selected, id)
		}
	}
	if env.clients.Home == "" {
		fmt.Fprintln(stderr, "reya-browser setup: cannot tell the home directory")
		return 1
	}

	exe, warn, err := setupExecutable(env)
	if err != nil {
		fmt.Fprintln(stderr, "reya-browser setup: cannot tell where this program is:", err)
		return 1
	}
	server := clients.Server{Name: "reya-browser", Command: exe, Args: append([]string{"mcp"}, extra...)}
	statuses := clients.Inspect(env.clients, server, selected)
	show := func(p string) string { return tildePath(env.clients, p) }

	if *list {
		for _, st := range statuses {
			fmt.Fprintln(stdout, listLine(st, show))
		}
		return 0
	}

	if warn != "" {
		fmt.Fprintln(stdout, "warning:", warn)
	}
	if *remove {
		fmt.Fprintf(stdout, "Removing the MCP server reya-browser:\n")
	} else {
		fmt.Fprintf(stdout, "MCP server reya-browser: %s\n", strings.Join(append([]string{exe}, server.Args...), " "))
		if viaService {
			fmt.Fprintln(stdout, "It sends every tool call to the background service: start that with `reya-browser start` (or `reya-browser service install`\nto start it at login). `reya-browser dashboard --open` then shows the agent's sessions, with the live view to take one over.")
		}
	}
	var work []clients.Status
	var missing []string
	failed := false
	for _, st := range statuses {
		switch {
		case st.Selected && st.Unsupported:
			fmt.Fprintf(stdout, "  %-24s not available on this OS\n", st.Client.Name)
			failed = true
		case st.Selected || len(selected) == 0 && st.Detected && !st.Unsupported:
			work = append(work, st)
		case len(selected) == 0 && !st.Unsupported:
			missing = append(missing, st.Client.Name)
		}
	}
	if len(work) == 0 {
		fmt.Fprintf(stdout, "No MCP client found. Name one with --client (%s).\n", strings.Join(clients.IDs(), ", "))
		if failed {
			return 1
		}
		return 0
	}
	pending := 0
	for _, st := range work {
		act := st.Plan(*remove)
		fmt.Fprintln(stdout, planLine(env.clients, st, act, *remove, show))
		for _, d := range st.Diff {
			if act == clients.ActionReplace {
				fmt.Fprintf(stdout, "  %-24s   %s\n", "", d)
			}
		}
		if st.Err != nil {
			failed = true
			if !*remove {
				fmt.Fprintf(stdout, "  %-24s   add it by hand:\n%s\n", "", indent(clients.Snippet(env.clients, st.Client, server), "      "))
			}
		}
		if act != clients.ActionNone {
			pending++
		}
	}
	if len(missing) > 0 {
		fmt.Fprintf(stdout, "  Not found: %s.\n", strings.Join(missing, ", "))
	}
	if pending == 0 {
		if failed {
			return 1
		}
		if *remove {
			fmt.Fprintln(stdout, "Nothing to remove.")
		} else {
			fmt.Fprintln(stdout, "Nothing to change: already set up.")
		}
		return 0
	}
	if *dryRun {
		fmt.Fprintln(stdout, "Dry run: nothing changed.")
		if failed {
			return 1
		}
		return 0
	}
	if !*yes {
		if env.confirm == nil {
			fmt.Fprintln(stdout, "Nothing changed: there is no terminal to ask on; pass --yes to make these changes.")
			if failed {
				return 1
			}
			return 0
		}
		if !env.confirm("Make these changes?") {
			fmt.Fprintln(stdout, "Nothing changed.")
			if failed {
				return 1
			}
			return 0
		}
	}

	var restart []string
	for _, st := range work {
		if st.Plan(*remove) == clients.ActionNone {
			continue
		}
		r := clients.Apply(context.Background(), env.clients, server, st, *remove)
		fmt.Fprintln(stdout, resultLine(st, r, show))
		switch {
		case r.Err != nil:
			failed = true
		case !r.Skipped:
			restart = append(restart, st.Client.Name)
		}
	}
	if len(restart) > 0 {
		if *remove {
			fmt.Fprintf(stdout, "Restart %s to drop the server.\n", joinNames(restart))
		} else {
			its := "its"
			if len(restart) > 1 {
				its = "their"
			}
			fmt.Fprintf(stdout, "Restart %s (or reload %s MCP servers), then ask the assistant: \"Open https://example.com and list its links\".\n", joinNames(restart), its)
		}
	}
	if failed {
		return 1
	}
	return 0
}

// setupExecutable is the path the clients should start: this binary with symbolic links
// followed, unless the reya-browser on PATH is the same file under a steadier name (a package
// manager's link, which survives upgrades). warn is set for a temporary build.
func setupExecutable(env setupEnv) (path, warn string, err error) {
	exe, err := env.executable()
	if err != nil {
		return "", "", err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return "", "", err
	}
	for _, d := range env.tempDirs {
		if d == "" {
			continue
		}
		dirs := []string{d}
		if real, err := filepath.EvalSymlinks(d); err == nil {
			dirs = append(dirs, real)
		}
		for _, d := range dirs {
			if rel, err := filepath.Rel(d, exe); err == nil && !strings.HasPrefix(rel, "..") {
				warn = exe + " is in a temporary directory (go run?); clients would start a file that may disappear. Install reya-browser and run setup from the installed binary."
			}
		}
	}
	if strings.Contains(exe, "go-build") {
		warn = exe + " is a temporary go build; clients would start a file that may disappear. Install reya-browser and run setup from the installed binary."
	}
	if env.clients.LookPath != nil {
		if p, err := env.clients.LookPath("reya-browser"); err == nil && filepath.IsAbs(p) && sameFile(p, exe) {
			exe = p
		}
	}
	return exe, warn, nil
}

func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// tildePath shortens a path under the home directory to ~/… (not on Windows).
func tildePath(e clients.Env, p string) string {
	if e.GOOS == "windows" || e.Home == "" {
		return p
	}
	if p == e.Home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, strings.TrimSuffix(e.Home, "/")+"/"); ok {
		return "~/" + rest
	}
	return p
}

func whereText(st clients.Status, show func(string) string) string {
	if st.Client.ID == "claude-code" {
		return "claude mcp, user scope (" + show(st.File) + ")"
	}
	return show(st.File)
}

func listLine(st clients.Status, show func(string) string) string {
	if st.Unsupported {
		return fmt.Sprintf("%-24s %-40s %s", st.Client.Name, "not available on this OS", "")
	}
	found := "not found"
	if st.Detected {
		by := st.DetectedBy
		if p, ok := strings.CutSuffix(by, " exists"); ok {
			by = show(p) + " exists"
		}
		found = "found: " + by
	}
	state := "not set up"
	switch {
	case st.Err != nil:
		state = "unreadable"
	case st.State == clients.StateSame:
		state = "set up"
	case st.State == clients.StateDifferent:
		state = "set up, other command"
	}
	return strings.TrimRight(fmt.Sprintf("%-24s %-22s %-40s %s", st.Client.Name, state, found, whereText(st, show)), " ")
}

func planLine(e clients.Env, st clients.Status, act clients.Action, remove bool, show func(string) string) string {
	what := ""
	switch {
	case st.Err != nil:
		return fmt.Sprintf("  %-24s cannot change %s: %v", st.Client.Name, whereText(st, show), st.Err)
	case act == clients.ActionAdd && !st.FileExists && st.Client.ID != "claude-code":
		what = "will add (new file)"
	case act == clients.ActionAdd:
		what = "will add"
	case act == clients.ActionReplace:
		what = "will update"
	case act == clients.ActionRemove:
		what = "will remove"
	case remove:
		what = "not set up"
	default:
		what = "already set up"
	}
	if act != clients.ActionNone && st.Client.ID == "claude-code" && st.CLI == "" {
		what += " (needs the claude command, which is not on PATH)"
	}
	return fmt.Sprintf("  %-24s %-20s %s", st.Client.Name, what, whereText(st, show))
}

func resultLine(st clients.Status, r clients.Result, show func(string) string) string {
	var what string
	switch {
	case r.Err != nil:
		return fmt.Sprintf("  %-24s failed: %v", st.Client.Name, r.Err)
	case r.Skipped:
		return fmt.Sprintf("  %-24s skipped: %s", st.Client.Name, r.Hint)
	case r.Action == clients.ActionAdd:
		what = "added"
	case r.Action == clients.ActionReplace:
		what = "updated"
	case r.Action == clients.ActionRemove:
		what = "removed"
	}
	line := fmt.Sprintf("  %-24s %-20s %s", st.Client.Name, what, whereText(st, show))
	if r.Backup != "" {
		line += " (backup " + filepath.Base(r.Backup) + ")"
	}
	return line
}

func joinNames(names []string) string {
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

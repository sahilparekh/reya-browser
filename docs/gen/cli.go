package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// commands lists the CLI commands that are not tool commands: each top-level command with its
// subcommands. The generator checks this table against the command switch in
// cmd/reya-browser/main.go, so a new top-level command cannot be left out. Tool commands
// (reya-browser <tool>) are described by the tools section.
var commands = []struct {
	name string
	subs []string
}{
	{"mcp", nil},
	{"setup", nil},
	{"start", nil},
	{"stop", nil},
	{"status", nil},
	{"daemon", nil},
	{"service", []string{"install", "uninstall", "status"}},
	{"dashboard", nil},
	{"version", nil},
	{"paths", nil},
	{"doctor", nil},
	{"update", nil},
	{"licenses", nil},
	{"browser", []string{"install", "list", "prune"}},
	{"secret", []string{"add", "remove", "provide", "log", "strikes", "unlock"}},
	{"session", []string{"pause", "resume", "takeover", "handback"}},
	{"login", nil},
	{"profile", []string{"check", "unmark", "secret-sites", "cookies"}},
	{"key", []string{"create", "list", "revoke", "rotate", "test"}},
	{"node", []string{"add", "list", "test", "drain", "undrain", "remove"}},
	{"webhook", []string{"list", "secret", "rotate", "test"}},
	{"trace", []string{"list", "log", "export", "dom"}},
	{"replay", []string{"list", "show", "save", "import", "delete", "run"}},
	{"help", nil},
}

// toolCommands are top-level words that are tools; their own help comes from the registry.
var toolCommands = map[string]bool{"secret": true, "session": true, "profile": true}

// gatherCLI builds the binary into a temporary directory and records, for every command, the
// flags its -h output names and the exit codes it lists. It runs with a scratch data directory,
// so it never touches the user's.
func gatherCLI(root string) ([]Command, error) {
	if err := checkCommandTable(root); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "reya-surface-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	bin := filepath.Join(tmp, "reya-browser")
	build := exec.Command("go", "build", "-o", bin, "./cmd/reya-browser")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("building the binary: %v\n%s", err, out)
	}
	home := filepath.Join(tmp, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return nil, err
	}
	help := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append(args, "-h")...)
		cmd.Dir = tmp
		cmd.Env = append(cleanEnv(), "REYA_BROWSER_HOME="+home, "REYA_BROWSER_NO_UPDATE_CHECK=1")
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		_ = cmd.Run()
		text := out.String()
		if strings.Contains(text, "unknown command") {
			return "", fmt.Errorf("reya-browser %s: %s", strings.Join(args, " "), strings.TrimSpace(text))
		}
		return text, nil
	}
	var out []Command
	for _, c := range commands {
		if c.name == "help" {
			out = append(out, Command{Command: "help", Flags: []string{}})
			continue
		}
		if len(c.subs) == 0 {
			text, err := help(c.name)
			if err != nil {
				return nil, err
			}
			out = append(out, Command{Command: c.name, Flags: flagsIn(text, c.name, ""), ExitCodes: exitCodesIn(text)})
			continue
		}
		texts := map[string]string{}
		if !toolCommands[c.name] {
			// A group: its help is an overview; the flags belong to its subcommands.
			text, err := help(c.name)
			if err != nil {
				return nil, err
			}
			texts[""] = text
			out = append(out, Command{Command: c.name, Flags: []string{}, ExitCodes: exitCodesIn(text)})
		}
		for _, sub := range c.subs {
			text, err := help(c.name, sub)
			if err != nil {
				return nil, err
			}
			texts[sub] = text
		}
		for _, sub := range c.subs {
			text := texts[sub]
			shared := ""
			for other, t := range texts {
				if other != sub && t == text {
					shared = sub // several commands print this text: take only what names sub
				}
			}
			out = append(out, Command{Command: c.name + " " + sub, Flags: flagsIn(text, c.name+" "+sub, shared),
				ExitCodes: exitCodesIn(text)})
		}
	}
	for i := range out {
		out[i].Aliases = aliases[out[i].Command]
	}
	return out, nil
}

// cleanEnv is the environment without REYA_BROWSER_* settings, so the user's own configuration
// cannot change what the help says.
func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "REYA_BROWSER_") && !strings.HasPrefix(kv, "XDG_") {
			env = append(env, kv)
		}
	}
	return env
}

var (
	// flagToken is a flag named in help text: after a line start, a space, '[' or '|', one or two
	// dashes and a lower-case name.
	flagToken = regexp.MustCompile(`(?:^|[\s\[|(,])--?([a-z][a-z0-9]*(?:-[a-z0-9]+)*)\b`)
	// flagDef is a line that defines a flag: it starts with one or two dashes.
	flagDef  = regexp.MustCompile(`^\s+--?([a-z][a-z0-9]*(?:-[a-z0-9]+)*)\b`)
	flagsOf  = regexp.MustCompile(`^Flags of ([a-z]+):`)
	exitLine = regexp.MustCompile(`(?i)^exit (codes|status)`)
	exitCode = regexp.MustCompile(`(?:^|[\s,:(])(\d{1,3})\s+(?:\(|[a-z])`)
)

// flagsIn lists the flags help text defines for a command, sorted, without -h and --help: the
// flags on its usage lines and on lines that define a flag. Flags only mentioned in prose do not
// count. When several commands print the same text (shared is the subcommand's name), only the
// usage line of this command and a "Flags of NAME:" section for it count.
func flagsIn(text, path, shared string) []string {
	seen := map[string]bool{}
	addAll := func(line string) {
		for _, m := range flagToken.FindAllStringSubmatch(line, -1) {
			seen[m[1]] = true
		}
	}
	lines := strings.Split(text, "\n")
	section := ""
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			section = ""
			continue
		}
		if m := flagsOf.FindStringSubmatch(trimmed); m != nil {
			section = m[1]
			continue
		}
		if idx := strings.Index(line, "reya-browser "+path); idx >= 0 && (shared == "" || usageOwn(line[idx:], path)) {
			addAll(usageSegment(line[idx+len("reya-browser "):], path))
			// Continuation lines of a long usage: indented, no command name of their own.
			for j := i + 1; j < len(lines); j++ {
				next := lines[j]
				if strings.TrimSpace(next) == "" || strings.Contains(next, "reya-browser") || !strings.HasPrefix(next, "   ") ||
					!strings.HasPrefix(strings.TrimSpace(next), "[") {
					break
				}
				addAll(next)
				i = j
			}
			continue
		}
		if shared != "" && section != shared {
			continue
		}
		if strings.HasPrefix(trimmed, "Usage") || strings.HasPrefix(trimmed, "usage") {
			if shared == "" && strings.Contains(line, "reya-browser") {
				continue // a usage line of another command
			}
		}
		if m := flagDef.FindStringSubmatch(line); m != nil {
			seen[m[1]] = true
		}
	}
	delete(seen, "h")
	delete(seen, "help")
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// usageOwn reports whether a usage line (from "reya-browser ") is the command's own: the word
// after the path ends there.
func usageOwn(line, path string) bool {
	rest := strings.TrimPrefix(line, "reya-browser "+path)
	return rest == "" || rest[0] == ' '
}

// usageSegment cuts a usage line such as "service install [--allow-root] | uninstall | status
// [--json]" down to the part about path.
func usageSegment(line, path string) string {
	parts := strings.Split(line, " | ")
	if len(parts) == 1 {
		return line
	}
	words := strings.Fields(path)
	sub := words[len(words)-1]
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if i == 0 {
			p = strings.TrimSpace(strings.TrimPrefix(p, strings.Join(words[:len(words)-1], " ")))
		}
		if f := strings.Fields(p); len(f) > 0 && f[0] == sub {
			return p
		}
	}
	return parts[0]
}

// exitCodesIn reads the paragraph that starts "Exit codes:" or "Exit status" and lists the
// numbers it gives meanings for.
func exitCodesIn(text string) []int {
	lines := strings.Split(text, "\n")
	seen := map[int]bool{}
	for i := 0; i < len(lines); i++ {
		if !exitLine.MatchString(strings.TrimSpace(lines[i])) {
			continue
		}
		para := lines[i]
		for j := i + 1; j < len(lines) && strings.TrimSpace(lines[j]) != ""; j++ {
			para += " " + lines[j]
		}
		para = strings.SplitN(para, ":", 2)[len(strings.SplitN(para, ":", 2))-1]
		for _, m := range exitCode.FindAllStringSubmatch(" "+para, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil {
				seen[n] = true
			}
		}
	}
	var out []int
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// aliases are the other names of top-level commands, read from main.go's switch.
var aliases = map[string][]string{}

// checkCommandTable reads the command switch of cmd/reya-browser/main.go: every case names a
// command of the table (its first word is the canonical name; the others become aliases).
func checkCommandTable(root string) error {
	p := filepath.Join(root, "cmd", "reya-browser", "main.go")
	f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, c := range commands {
		known[c.name] = true
	}
	var missing []string
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "run" {
			return true
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok || found {
				return true
			}
			found = true
			for _, st := range sw.Body.List {
				cc := st.(*ast.CaseClause)
				var names []string
				for _, e := range cc.List {
					if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, err := strconv.Unquote(lit.Value); err == nil && !strings.HasPrefix(s, "-") {
							names = append(names, s)
						}
					}
				}
				if len(names) == 0 {
					continue
				}
				if !known[names[0]] {
					missing = append(missing, names[0])
					continue
				}
				if len(names) > 1 {
					aliases[names[0]] = slices.Clone(names[1:])
				}
			}
			return false
		})
		return false
	})
	if !found {
		return errors.New("cmd/reya-browser/main.go: no command switch in run")
	}
	if len(missing) > 0 {
		return fmt.Errorf("cmd/reya-browser/main.go has commands the docs/gen command table lacks: %s (add them to commands in docs/gen/cli.go)",
			strings.Join(missing, ", "))
	}
	return nil
}

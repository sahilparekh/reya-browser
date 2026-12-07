// Package clients registers the MCP server with the MCP clients (coding assistants and chat
// apps) installed on this machine: it finds each client's user-level settings file, reads
// whether the server is in it, and adds, updates or removes that one entry and nothing else.
//
// Every location comes from an Env (home directory, environment variables, OS, PATH lookup), so
// the layout of every OS can be tested on any OS. JSON files are edited in place (see
// jsonedit.go) and TOML files table by table (see tomledit.go): the rest of a file keeps its
// bytes. A file is backed up before it changes and replaced atomically.
package clients

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Env is what the package needs from the system.
type Env struct {
	GOOS string
	Home string
	// Getenv reads APPDATA, XDG_CONFIG_HOME, CODEX_HOME and COPILOT_HOME.
	Getenv func(string) string
	// LookPath finds a client's command on PATH.
	LookPath func(string) (string, error)
	// Run runs a client's command and returns its combined output.
	Run func(ctx context.Context, name string, args ...string) (string, error)
	// Join joins path elements (filepath.Join; tests pass a Windows joiner to check paths).
	Join func(...string) string
	Now  func() time.Time
}

func (e Env) getenv(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(k)
}

func (e Env) join(elem ...string) string {
	if e.Join != nil {
		return e.Join(elem...)
	}
	return filepath.Join(elem...)
}

func (e Env) home(elem ...string) string { return e.join(append([]string{e.Home}, elem...)...) }

// appData is %APPDATA% on Windows.
func (e Env) appData() string {
	if a := e.getenv("APPDATA"); a != "" {
		return a
	}
	return e.home("AppData", "Roaming")
}

// configHome is $XDG_CONFIG_HOME, else ~/.config.
func (e Env) configHome() string {
	if x := e.getenv("XDG_CONFIG_HOME"); x != "" && strings.HasPrefix(x, "/") {
		return x
	}
	return e.home(".config")
}

// Server is the entry to register.
type Server struct {
	Name    string
	Command string
	Args    []string
}

// kind is how a client keeps its MCP servers.
type kind int

const (
	kindJSON      kind = iota // a JSON file, edited in place
	kindTOML                  // Codex's config.toml
	kindClaudeCLI             // `claude mcp add|remove --scope user`; ~/.claude.json is only read
)

// Client is one MCP client this package knows.
type Client struct {
	ID   string // used with --client
	Name string // shown to people
	kind kind
	// file is the settings file on e.GOOS, or "" where the client does not exist.
	file func(e Env) string
	// markers are directories or files whose presence means the client is installed.
	markers func(e Env) []string
	// commands are its commands whose presence on PATH means it is installed.
	commands []string
	shape    jsonShape
	// fields are the keys of the entry this program owns, with their values.
	fields func(s Server) object
}

func plainFields(s Server) object {
	return object{{Key: "command", Value: s.Command}, {Key: "args", Value: nonNil(s.Args)}}
}

func stdioFields(s Server) object {
	return append(object{{Key: "type", Value: "stdio"}}, plainFields(s)...)
}

func nonNil(a []string) []string {
	if a == nil {
		return []string{}
	}
	return a
}

// vscodeUser is VS Code's user settings folder (folder is "Code" or "Code - Insiders").
func vscodeUser(e Env, folder string) string {
	switch e.GOOS {
	case "windows":
		return e.join(e.appData(), folder, "User")
	case "darwin":
		return e.home("Library", "Application Support", folder, "User")
	default:
		return e.home(".config", folder, "User")
	}
}

func everywhere(f func(e Env) string) func(e Env) string { return f }

func unixOnly(f func(e Env) string) func(e Env) string {
	return func(e Env) string {
		if e.GOOS == "windows" {
			return ""
		}
		return f(e)
	}
}

// All lists the clients, in the order they are shown.
func All() []Client {
	return []Client{
		{
			ID: "claude-code", Name: "Claude Code", kind: kindClaudeCLI,
			file:     everywhere(func(e Env) string { return e.home(".claude.json") }),
			markers:  func(e Env) []string { return []string{e.home(".claude"), e.home(".claude.json")} },
			commands: []string{"claude"},
			shape:    jsonShape{Container: []string{"mcpServers"}},
			fields:   plainFields,
		},
		{
			ID: "claude-desktop", Name: "Claude Desktop", kind: kindJSON,
			file: func(e Env) string {
				return e.join(claudeDesktopDir(e), "claude_desktop_config.json")
			},
			markers: func(e Env) []string { return []string{claudeDesktopDir(e)} },
			shape:   jsonShape{Container: []string{"mcpServers"}},
			fields:  plainFields,
		},
		{
			ID: "codex", Name: "Codex", kind: kindTOML,
			file:     everywhere(func(e Env) string { return e.join(codexHome(e), "config.toml") }),
			markers:  func(e Env) []string { return []string{codexHome(e)} },
			commands: []string{"codex"},
			fields:   plainFields,
		},
		{
			ID: "gemini", Name: "Gemini CLI", kind: kindJSON,
			file:     everywhere(func(e Env) string { return e.home(".gemini", "settings.json") }),
			markers:  func(e Env) []string { return []string{e.home(".gemini")} },
			commands: []string{"gemini"},
			shape:    jsonShape{Container: []string{"mcpServers"}},
			fields:   plainFields,
		},
		{
			ID: "cursor", Name: "Cursor", kind: kindJSON,
			file:     everywhere(func(e Env) string { return e.home(".cursor", "mcp.json") }),
			markers:  func(e Env) []string { return []string{e.home(".cursor")} },
			commands: []string{"cursor"},
			shape:    jsonShape{Container: []string{"mcpServers"}, JSONC: true},
			fields:   stdioFields,
		},
		{
			ID: "vscode", Name: "VS Code", kind: kindJSON,
			file: everywhere(func(e Env) string { return e.join(copilotHome(e), "mcp-config.json") }),
			markers: func(e Env) []string {
				return []string{vscodeUser(e, "Code"), vscodeUser(e, "Code - Insiders"), copilotHome(e)}
			},
			commands: []string{"code", "code-insiders"},
			shape:    jsonShape{Container: []string{"mcpServers"}, JSONC: true},
			fields:   stdioFields,
		},
		{
			// The profile mcp.json, which VS Code's editor-managed (Local) MCP handling reads.
			ID: "vscode-profile", Name: "VS Code profile", kind: kindJSON,
			file:    everywhere(func(e Env) string { return e.join(vscodeUser(e, "Code"), "mcp.json") }),
			markers: func(e Env) []string { return []string{vscodeUser(e, "Code")} },
			shape:   jsonShape{Container: []string{"servers"}, JSONC: true},
			fields:  stdioFields,
		},
		{
			ID: "vscode-insiders-profile", Name: "VS Code Insiders profile", kind: kindJSON,
			file:    everywhere(func(e Env) string { return e.join(vscodeUser(e, "Code - Insiders"), "mcp.json") }),
			markers: func(e Env) []string { return []string{vscodeUser(e, "Code - Insiders")} },
			shape:   jsonShape{Container: []string{"servers"}, JSONC: true},
			fields:  stdioFields,
		},
		{
			ID: "windsurf", Name: "Windsurf", kind: kindJSON,
			file: everywhere(func(e Env) string { return e.join(devinDir(e), "mcp_config.json") }),
			markers: func(e Env) []string {
				return []string{devinDir(e), e.home(".codeium", "windsurf")}
			},
			commands: []string{"windsurf"},
			shape:    jsonShape{Container: []string{"mcpServers"}},
			fields:   plainFields,
		},
		{
			ID: "zed", Name: "Zed", kind: kindJSON,
			file:     unixOnly(func(e Env) string { return e.home(".config", "zed", "settings.json") }),
			markers:  func(e Env) []string { return []string{e.home(".config", "zed")} },
			commands: []string{"zed"},
			shape:    jsonShape{Container: []string{"context_servers"}, JSONC: true},
			fields:   plainFields,
		},
		{
			ID: "kiro", Name: "Kiro", kind: kindJSON,
			file:    everywhere(func(e Env) string { return e.home(".kiro", "settings", "mcp.json") }),
			markers: func(e Env) []string { return []string{e.home(".kiro")} },
			shape:   jsonShape{Container: []string{"mcpServers"}},
			fields:  plainFields,
		},
	}
}

func claudeDesktopDir(e Env) string {
	switch e.GOOS {
	case "windows":
		return e.join(e.appData(), "Claude")
	case "darwin":
		return e.home("Library", "Application Support", "Claude")
	default:
		return e.home(".config", "Claude")
	}
}

// codexHome is $CODEX_HOME, else ~/.codex.
func codexHome(e Env) string {
	if c := e.getenv("CODEX_HOME"); c != "" {
		return c
	}
	return e.home(".codex")
}

// copilotHome is $COPILOT_HOME, else ~/.copilot.
func copilotHome(e Env) string {
	if c := e.getenv("COPILOT_HOME"); c != "" {
		return c
	}
	return e.home(".copilot")
}

// devinDir is where Windsurf (now Devin Desktop) keeps Cascade's mcp_config.json.
func devinDir(e Env) string {
	if e.GOOS == "windows" {
		return e.join(e.appData(), "devin")
	}
	return e.join(e.configHome(), "devin")
}

// IDs lists the client ids.
func IDs() []string {
	var ids []string
	for _, c := range All() {
		ids = append(ids, c.ID)
	}
	return ids
}

// File is the client's settings file on this OS, or "" where it does not exist.
func (c Client) File(e Env) string { return c.file(e) }

// State is what a client's settings hold for the server.
type State int

const (
	StateMissing   State = iota // no entry (or no file)
	StateSame                   // the entry is as it would be written
	StateDifferent              // an entry of that name with another command or arguments
	StateError                  // the file could not be read or understood
)

// Status is what Inspect found for one client.
type Status struct {
	Client Client
	// File is the settings file (for Claude Code, the file it keeps user servers in).
	File string
	// Unsupported: the client does not exist on this OS.
	Unsupported bool
	// Detected and how: "~/.codex exists", "codex on PATH".
	Detected   bool
	DetectedBy string
	// Selected: named with --client (so it is processed even when not detected).
	Selected bool
	// CLI is the path of the client's command, for Claude Code.
	CLI string
	// FileExists: the settings file exists.
	FileExists bool
	State      State
	// Diff lists how an existing entry differs: "command: OLD -> NEW".
	Diff []string
	Err  error

	real string // the file to write: File with symlinks followed
	src  []byte
	mode os.FileMode
}

// Inspect looks at every client: whether it is installed and what its settings hold.
func Inspect(e Env, s Server, selected []string) []Status {
	var out []Status
	for _, c := range All() {
		st := Status{Client: c, Selected: slices.Contains(selected, c.ID)}
		st.File = c.file(e)
		if st.File == "" {
			st.Unsupported = true
			out = append(out, st)
			continue
		}
		detect(e, &st)
		read(e, s, &st)
		out = append(out, st)
	}
	return out
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func detect(e Env, st *Status) {
	c := st.Client
	for _, m := range append([]string{st.File}, c.markers(e)...) {
		if exists(m) {
			st.Detected, st.DetectedBy = true, m+" exists"
			break
		}
	}
	for _, cmd := range c.commands {
		if e.LookPath == nil {
			break
		}
		p, err := e.LookPath(cmd)
		if err != nil {
			continue
		}
		if c.kind == kindClaudeCLI {
			st.CLI = p
		}
		if !st.Detected {
			st.Detected, st.DetectedBy = true, cmd+" on PATH"
		}
		break
	}
}

// read loads the settings file and compares its entry with s.
func read(e Env, s Server, st *Status) {
	st.State = StateMissing
	real, err := resolveLink(st.File)
	if err != nil {
		st.State, st.Err = StateError, err
		return
	}
	st.real = real
	fi, err := os.Stat(real)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		st.State, st.Err = StateError, err
		return
	}
	if fi.IsDir() {
		st.State, st.Err = StateError, fmt.Errorf("%s is a directory", st.File)
		return
	}
	src, err := os.ReadFile(real)
	if err != nil {
		st.State, st.Err = StateError, err
		return
	}
	st.FileExists, st.src, st.mode = true, src, fi.Mode().Perm()
	var entry map[string]any
	var found bool
	switch st.Client.kind {
	case kindTOML:
		entry, found, err = tomlEntry(src, s.Name)
	default:
		var v any
		v, found, err = jsonEntry(src, st.Client.shape, s.Name)
		if found {
			entry, _ = v.(map[string]any)
			if entry == nil {
				entry = map[string]any{}
			}
		}
	}
	if err != nil {
		st.State, st.Err = StateError, fmt.Errorf("cannot be read faithfully: %w", err)
		return
	}
	if !found {
		return
	}
	for _, f := range st.Client.fields(s) {
		if f.Key == "type" && st.Client.kind == kindClaudeCLI {
			continue
		}
		want := normal(f.Value)
		if !reflect.DeepEqual(entry[f.Key], want) {
			st.Diff = append(st.Diff, fmt.Sprintf("%s: %s -> %s", f.Key, show(entry[f.Key]), show(want)))
		}
	}
	if len(st.Diff) == 0 {
		st.State = StateSame
	} else {
		st.State = StateDifferent
	}
}

func show(v any) string {
	if v == nil {
		return "(none)"
	}
	b, _ := marshal(v)
	return string(b)
}

// Action is what Apply does (or would do) for a status.
type Action string

const (
	ActionNone    Action = ""
	ActionAdd     Action = "add"
	ActionReplace Action = "replace"
	ActionRemove  Action = "remove"
)

// Plan is the action for a status: remove takes the entry out, else it is added or replaced.
func (st Status) Plan(remove bool) Action {
	if st.Unsupported || st.Err != nil {
		return ActionNone
	}
	switch {
	case remove && (st.State == StateSame || st.State == StateDifferent):
		return ActionRemove
	case remove:
		return ActionNone
	case st.State == StateMissing:
		return ActionAdd
	case st.State == StateDifferent:
		return ActionReplace
	}
	return ActionNone
}

// Result is what Apply did.
type Result struct {
	Action Action
	// Backup is the copy of the file made before it changed.
	Backup string
	// Skipped: nothing was done, for the reason in Hint (Claude Code without its command).
	Skipped bool
	Hint    string
	Err     error
}

// ClaudeAddArgs are the arguments of the claude command that adds the server for the user.
func ClaudeAddArgs(s Server) []string {
	return append([]string{"mcp", "add", "--scope", "user", s.Name, "--", s.Command}, s.Args...)
}

// ClaudeRemoveArgs are the arguments of the claude command that removes it.
func ClaudeRemoveArgs(s Server) []string {
	return []string{"mcp", "remove", "--scope", "user", s.Name}
}

// Apply carries out st.Plan(remove).
func Apply(ctx context.Context, e Env, s Server, st Status, remove bool) Result {
	act := st.Plan(remove)
	r := Result{Action: act}
	if act == ActionNone {
		return r
	}
	if st.Client.kind == kindClaudeCLI {
		return applyClaude(ctx, e, s, st, r)
	}
	var out []byte
	var err error
	switch {
	case st.Client.kind == kindTOML && act == ActionRemove:
		out, err = tomlRemove(st.src, s.Name)
	case st.Client.kind == kindTOML:
		out, err = tomlSet(st.src, s.Name, s.Command, nonNil(s.Args))
	case act == ActionRemove:
		out, err = jsonRemove(st.src, st.Client.shape, s.Name)
	default:
		out, err = jsonSet(st.src, st.Client.shape, s.Name, st.Client.fields(s))
		if err == nil && !st.FileExists && len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, '\n')
		}
	}
	if err != nil {
		r.Err = err
		return r
	}
	r.Backup, r.Err = writeFile(e, st, out)
	return r
}

func applyClaude(ctx context.Context, e Env, s Server, st Status, r Result) Result {
	cmd := "claude " + strings.Join(quoteAll(e.GOOS, ClaudeAddArgs(s)), " ")
	if r.Action == ActionRemove {
		cmd = "claude " + strings.Join(quoteAll(e.GOOS, ClaudeRemoveArgs(s)), " ")
	}
	if st.CLI == "" || e.Run == nil {
		r.Skipped = true
		r.Hint = "the claude command is not on PATH; run: " + cmd
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if r.Action == ActionRemove || r.Action == ActionReplace {
		if out, err := e.Run(ctx, st.CLI, ClaudeRemoveArgs(s)...); err != nil {
			r.Err = fmt.Errorf("claude mcp remove: %v: %s", err, strings.TrimSpace(out))
			return r
		}
	}
	if r.Action != ActionRemove {
		if out, err := e.Run(ctx, st.CLI, ClaudeAddArgs(s)...); err != nil {
			r.Err = fmt.Errorf("claude mcp add: %v: %s", err, strings.TrimSpace(out))
		}
	}
	return r
}

// quoteAll quotes words for showing a command a person can paste into a shell of goos.
func quoteAll(goos string, words []string) []string {
	out := make([]string, len(words))
	for i, w := range words {
		switch {
		case goos == "windows" && (w == "" || strings.ContainsAny(w, " \t&|<>^()")):
			out[i] = `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
		case goos == "windows" || w != "" && !strings.ContainsAny(w, " \t\"'\\$`&|;<>()*?![]{}#~"):
			out[i] = w
		default:
			out[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
	}
	return out
}

// Snippet is the entry as it would appear in the client's file, for pasting by hand.
func Snippet(e Env, c Client, s Server) string {
	switch c.kind {
	case kindClaudeCLI:
		return "claude " + strings.Join(quoteAll(e.GOOS, ClaudeAddArgs(s)), " ")
	case kindTOML:
		return "[" + tomlServers + "." + tomlKey(s.Name) + "]\ncommand = " + tomlQuote(s.Command) +
			"\nargs = " + tomlArray(nonNil(s.Args))
	}
	var v any = object{{Key: s.Name, Value: c.fields(s)}}
	for i := len(c.shape.Container) - 1; i >= 0; i-- {
		v = object{{Key: c.shape.Container[i], Value: v}}
	}
	return render(v, "", "  ")
}

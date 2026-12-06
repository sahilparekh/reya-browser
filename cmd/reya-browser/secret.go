package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// isVaultCommand reports whether a `secret` command line is an operator command (it writes
// the vault) rather than the agent tool of the same name (which can only list, describe and
// request).
func isVaultCommand(args []string) bool {
	if len(args) < 2 || args[0] != "secret" {
		return false
	}
	switch args[1] {
	case "add", "remove", "rm":
		return true
	}
	return false
}

// vaultEnv is how the operator commands reach the vault; tests give a scratch directory and key.
type vaultEnv struct {
	Dirs    config.Dirs
	Sources []vault.KeySource // nil: the configured key sources (environment, key file, OS keyring)
	Scratch bool
	Stdin   *os.File
	Log     *slog.Logger
}

func defaultVaultEnv(stderr io.Writer) (vaultEnv, error) {
	dirs, err := config.ResolveDirs()
	if err != nil {
		return vaultEnv{}, err
	}
	if err := dirs.Ensure(); err != nil {
		return vaultEnv{}, err
	}
	return vaultEnv{Dirs: dirs, Stdin: os.Stdin,
		Log: slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))}, nil
}

func (e vaultEnv) open() (*vault.Vault, error) {
	sources := e.Sources
	if sources == nil {
		var err error
		sources, err = vault.DefaultKeySources(vault.KeyConfig{Keyring: true, Configured: true})
		if err != nil {
			return nil, err
		}
	}
	return vault.Open(runtime.VaultDir(e.Dirs), vault.Options{Sources: sources, Create: true, Scratch: e.Scratch,
		DataDir: e.Dirs.Data, Logger: e.Log})
}

const secretUsage = `Usage:
  reya-browser secret add NAME --domains SITE[,SITE…] [--kind password] [--stdin]
  reya-browser secret remove NAME
  reya-browser secret list | describe NAME     (the same as the agent tool)

add stores a value in the encrypted vault. It asks for the value without echo, or reads it from
stdin with --stdin; the value is never shown again. Agents use it by name, as
<secret>NAME</secret>, and only on the sites given with --domains.

Flags of add:
`

// runVault runs `secret add` and `secret remove`. These are for the person at the terminal:
// no agent tool can store a value, because a value passed through a tool call has already been
// seen by the model.
func runVault(args []string, env vaultEnv, stdout, stderr io.Writer) int {
	verb, rest := args[1], args[2:]
	fs := flag.NewFlagSet("secret "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	domains := fs.String("domains", "", "comma-separated sites the secret may be typed into (example.com, *.example.com)")
	anyDomain := fs.Bool("any-domain", false, "allow every site (not recommended)")
	kind := fs.String("kind", "password", "password, username, api_key, totp_seed, basic_auth or note")
	embed := fs.String("embed-origins", "", "comma-separated origins allowed to embed the login frame, or to open the login page in a window they keep a reference to")
	sessions := fs.String("sessions", "", "comma-separated session names (or profile:NAME) that may use it; empty = any")
	note := fs.String("note", "", "a note shown to agents")
	fromStdin := fs.Bool("stdin", false, "read the value from stdin instead of prompting")
	fs.Usage = func() {
		fmt.Fprint(stderr, secretUsage)
		fs.PrintDefaults()
	}
	// Accept the name before or after the flags.
	var name string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	extra := fs.Args()
	if name == "" && len(extra) > 0 {
		name, extra = extra[0], extra[1:]
	}
	if len(extra) > 0 {
		// The stray word may well be the value itself: never print it back.
		msg := "unexpected extra argument"
		if verb == "add" {
			msg += "; the value is never taken as an argument: type it at the prompt, or pipe it with --stdin"
		}
		fmt.Fprintf(stderr, "reya-browser secret %s: %s\n", verb, msg)
		return 2
	}
	if name == "" {
		fmt.Fprintf(stderr, "reya-browser secret %s: give the secret's NAME\n", verb)
		return 2
	}
	fail := func(err error) int {
		msg := err.Error()
		var e *action.Error
		if errors.As(err, &e) && e.Hint != "" {
			msg += "\n  " + e.Hint
		}
		fmt.Fprintf(stderr, "reya-browser secret %s: %s\n", verb, msg)
		return 1
	}

	if verb == "rm" || verb == "remove" {
		v, err := env.open()
		if err != nil {
			return fail(err)
		}
		defer v.Close()
		if err := v.Delete(name, vault.ActorCLI); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "removed %s\n", name)
		return 0
	}

	k, err := vault.ParseKind(*kind)
	if err != nil {
		return fail(err)
	}
	scope := vault.ScopeUpdate{AnyDomain: *anyDomain}
	if list := splitList(*domains); len(list) > 0 {
		scope.Domains = &list
	} else if !*anyDomain {
		fmt.Fprintln(stderr, "reya-browser secret add: give --domains (the sites it may be typed into), or --any-domain")
		return 2
	}
	if list := splitList(*embed); len(list) > 0 {
		scope.EmbedOrigins = &list
	}
	if list := splitList(*sessions); len(list) > 0 {
		scope.Sessions = &list
	}
	if *note != "" {
		scope.Note = note
	}

	value, err := readValue(env.Stdin, *fromStdin, name, stderr)
	if err != nil {
		return fail(err)
	}
	defer clear(value)
	if len(value) == 0 {
		fmt.Fprintln(stderr, "reya-browser secret add: the value is empty; nothing was stored")
		return 2
	}
	v, err := env.open()
	if err != nil {
		return fail(err)
	}
	defer v.Close()
	res, err := v.Put(vault.PutRequest{Name: name, Kind: k, Value: value, Scope: scope, Actor: vault.ActorCLI})
	if err != nil {
		return fail(err)
	}
	for _, w := range res.Warnings {
		fmt.Fprintln(stderr, "warning:", w)
	}
	what := "added"
	if !res.Created {
		what = "updated"
	}
	sites := strings.Join(res.Meta.Domains, ",")
	if res.Meta.AnyDomain {
		sites = "any site"
	}
	fmt.Fprintf(stdout, "%s %s (%s) for %s; agents use it as <secret>%s</secret>\n", what, res.Meta.Name, res.Meta.Kind, sites, res.Meta.Name)
	return 0
}

// readValue reads a secret value: from stdin when asked (one value, a single trailing newline
// dropped), otherwise from the terminal without echo.
func readValue(in *os.File, fromStdin bool, name string, stderr io.Writer) ([]byte, error) {
	if in == nil {
		return nil, errors.New("no input to read the value from")
	}
	if fromStdin {
		b, err := io.ReadAll(io.LimitReader(bufio.NewReader(in), 64<<10))
		if err != nil {
			return nil, errors.New("the value could not be read from stdin")
		}
		return trimNewline(b), nil
	}
	if !isTerminal(in) {
		return nil, errors.New("stdin is not a terminal; pipe the value with --stdin")
	}
	fmt.Fprintf(stderr, "Value for %s (not shown): ", name)
	b, err := readHidden(in)
	fmt.Fprintln(stderr)
	if err != nil {
		return nil, errors.New("the value could not be read")
	}
	return b, nil
}

func trimNewline(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
		if n := len(b); n > 0 && b[n-1] == '\r' {
			b = b[:n-1]
		}
	}
	return b
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

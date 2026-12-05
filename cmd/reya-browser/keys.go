package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/httpapi"
	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// ---- the daemon's remote-access setup ----

// remoteState is what the daemon needs for remote access: the key store and the TLS
// configuration of the TCP listener (nil for plain HTTP).
type remoteState struct {
	keys *apikey.Store
	tls  *tls.Config
}

// remoteSetup opens the key store, loads the TLS certificate and warns about every setting that
// widens who can reach the service.
func remoteSetup(cfg config.Config, dirs config.Dirs, log *slog.Logger) (*remoteState, error) {
	rs := &remoteState{keys: apikey.Open(filepath.Join(dirs.Data, apikey.FileName))}
	if err := rs.keys.Refresh(); err != nil {
		// Keys are refused until the file is fixed; the tokens still work.
		log.Error("the API key store cannot be read; every API key is refused until it is fixed", "err", err)
	}
	srv := cfg.Server
	if srv.TLS() {
		tc, err := httpapi.TLSConfig(srv.TLSCert, srv.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("server.tls_cert / server.tls_key: %w", err)
		}
		rs.tls = tc
	}
	remote := !config.IsLoopback(srv.Bind)
	if remote && srv.InsecureRemote && !srv.TLS() {
		log.Warn("PLAIN HTTP BEYOND THIS MACHINE: tokens and API keys cross the network unencrypted (server.insecure_remote); use it only on a network you trust end to end")
	}
	if srv.AgentTokenRemote {
		log.Warn("the agent token is accepted from other machines (server.agent_token_remote); prefer API keys")
	}
	if srv.OperatorRemote {
		log.Warn("the operator token is accepted from other machines (server.operator_remote)")
	}
	if len(srv.TrustedProxies) > 0 {
		log.Info("forwarding headers are believed from the trusted proxies only", "trusted_proxies", strings.Join(srv.TrustedProxies, ","))
	}
	return rs, nil
}

// wrap applies the transport rule to the TCP listener: a listener beyond this machine needs TLS
// or server.insecure_remote, and with a certificate it speaks HTTPS only.
func (rs *remoteState) wrap(l net.Listener, srv config.Server) (net.Listener, error) {
	if p := srv.TransportProblem(); p != "" {
		_ = l.Close()
		return nil, errors.New(p)
	}
	if rs.tls != nil {
		return tls.NewListener(l, rs.tls), nil
	}
	return l, nil
}

// ---- reya-browser key ----

// frontKeyRate is a front key's default request budget per minute.
const frontKeyRate = 60000

const keyUsage = `usage:
  reya-browser key create NAME [--expires 30d|2027-01-31] [--cidr NETS] [--tools TOOLS]
                               [--max-sessions N] [--profiles NAMES|*] [--secrets NAMES] [--rate N]
                               [--max-clients N] [--max-streams N] [--front] [--out FILE] [--json]
  reya-browser key list [--all] [--json]
  reya-browser key revoke ID|NAME
  reya-browser key rotate ID|NAME [--out FILE] [--json]
  reya-browser key test [--url URL] [--key-file FILE] [--ca FILE]

API keys let agents on other machines use the service. Each key has a name, the agent role,
an optional expiry and optional restrictions. The key itself is shown once, when it is made
or rotated (on stdout, or written to --out with mode 0600); the service keeps only its digest.
Revoking or rotating takes effect at once, in a running service too: a revoked key's clients
end and its sessions close; a rotated key keeps its sessions, and its old secret stops working.

  --cidr NETS        addresses or networks the key is accepted from (comma-separated)
  --tools TOOLS      the tools it may call, within mcp.tools (comma-separated; default all)
  --max-sessions N   sessions it may have open at once (default: half of sessions.max, at least 1)
  --profiles NAMES   persistent profiles it may open or manage, or * for all (default: none,
                     throwaway sessions only)
  --secrets NAMES    vault secrets it may see and type (comma-separated; default all)
  --rate N           requests per minute (default server.key_rate)
  --max-clients N    API clients it may have at once (default: a quarter of the service's)
  --max-streams N    event streams it may have open at once (default: a quarter)
  --front            the key of a front service (reya-browser node add on another machine): it
                     carries the Reya-Tenant header, which keeps the front's agents apart here;
                     its sessions, tools, profiles and secrets stay within this key's limits
                     (default --rate 60000)

All keys together leave a quarter of the sessions, clients and event streams (at least one) to
the callers on the service's own machine.

key test calls the service at --url (or REYA_BROWSER_URL) with the key in --key-file (or
REYA_BROWSER_KEY_FILE, or REYA_BROWSER_KEY) and says what the key may do. --ca (or
REYA_BROWSER_CA_FILE) adds certificates to trust. A key is never taken on the command line.
`

func runKey(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" ||
		(args[0] == "revoke" && helpRequested(args[1:])) { // revoke has no flags of its own
		fmt.Fprint(stdout, keyUsage)
		return 0
	}
	cmd := "key " + args[0]
	switch args[0] {
	case "create", "list", "revoke", "rotate":
	case "test":
		return runKeyTest(args[1:], stdout, stderr)
	default:
		fmt.Fprint(stderr, keyUsage)
		return 2
	}
	loaded, dirs, code := loadForService(cmd, stderr)
	if code != 0 {
		return code
	}
	store := apikey.Open(filepath.Join(dirs.Data, apikey.FileName))
	running := newController(loaded.Config, dirs).running()
	switch args[0] {
	case "create":
		return keyCreate(cmd, store, args[1:], stdout, stderr)
	case "list":
		return keyList(cmd, store, args[1:], stdout, stderr)
	case "revoke":
		return keyRevoke(cmd, store, running, args[1:], stdout, stderr)
	default:
		return keyRotate(cmd, store, running, args[1:], stdout, stderr)
	}
}

// splitArgs parses flags placed before or after one positional argument.
func splitArgs(fs *flag.FlagSet, args []string) (string, error) {
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return "", nil
	}
	pos := rest[0]
	if err := fs.Parse(rest[1:]); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected argument %q", oneLine(fs.Arg(0), 40))
	}
	return pos, nil
}

// helpRequested reports a -h, -help or --help word among args. Use it only where no flag takes a
// value that could be that word.
func helpRequested(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "-h", "-help", "--help":
			return true
		}
	}
	return false
}

func flagError(cmd string, err error, stderr io.Writer) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
	return 2
}

// parseExpiry reads "30d", "12h", "2027-01-31" (the end of that day, UTC) or an RFC 3339 time.
func parseExpiry(v string, now time.Time) (*time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" || v == "never" {
		return nil, nil
	}
	if n, ok := strings.CutSuffix(v, "d"); ok {
		if d, err := strconv.Atoi(n); err == nil && d > 0 && d <= 3650 {
			t := now.Add(time.Duration(d) * 24 * time.Hour)
			return &t, nil
		}
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		t := now.Add(d)
		return &t, nil
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		t = t.Add(24*time.Hour - time.Second)
		return &t, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return &t, nil
	}
	return nil, fmt.Errorf("--expires %q: give a duration (30d, 12h), a date (2027-01-31) or an RFC 3339 time", oneLine(v, 40))
}

func knownTool(name string) bool {
	sp, ok := tools.Default().Lookup(name)
	return ok && sp.Name == name && !sp.Planned
}

func keyCreate(cmd string, store *apikey.Store, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	expires := fs.String("expires", "", "when the key stops working: 30d, 12h, 2027-01-31 or an RFC 3339 time")
	cidr := fs.String("cidr", "", "addresses or networks the key is accepted from, comma-separated")
	toolList := fs.String("tools", "", "tools the key may call, comma-separated (default all the service serves)")
	maxSessions := fs.Int("max-sessions", 0, "sessions the key may have open at once (0: half of sessions.max, at least 1)")
	profiles := fs.String("profiles", "", "persistent profiles the key may use, comma-separated, or * (default none)")
	rate := fs.Int("rate", 0, "requests per minute (0: server.key_rate)")
	maxClients := fs.Int("max-clients", 0, "API clients the key may have at once (0: a quarter of the service's)")
	maxStreams := fs.Int("max-streams", 0, "event streams the key may have open at once (0: a quarter of the service's)")
	secrets := fs.String("secrets", "", "vault secrets the key may see and use, comma-separated (default all)")
	out := fs.String("out", "", "write the key to this new file (mode 0600) instead of stdout")
	jsonOut := fs.Bool("json", false, "print the key and its record as JSON")
	front := fs.Bool("front", false, "a key for a front service that places sessions here (see `reya-browser node -h`)")
	name, err := splitArgs(fs, args)
	if err != nil {
		return flagError(cmd, err, stderr)
	}
	if name == "" {
		fmt.Fprint(stderr, keyUsage)
		return 2
	}
	if *front && *rate == 0 {
		// A front carries the calls of all its agents: a single agent's budget would throttle them.
		*rate = frontKeyRate
	}
	if code := checkOut(cmd, *out, stderr); code != 0 {
		return code
	}
	exp, err := parseExpiry(*expires, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 2
	}
	k, whole, err := store.Create(apikey.Spec{Name: name, Expires: exp, KnownTool: knownTool,
		Restrict: apikey.Restrictions{CIDRs: splitList(*cidr), Tools: splitList(*toolList), MaxSessions: *maxSessions,
			Profiles: splitList(*profiles), Rate: *rate, MaxClients: *maxClients, MaxStreams: *maxStreams,
			Secrets: splitList(*secrets), Front: *front}})
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 1
	}
	return showKey(cmd, k, whole, "created", *out, *jsonOut, stdout, stderr)
}

// showKey hands over a new key once: to --out, or on stdout (alone, so a script can capture
// it), with its description on stderr.
func showKey(cmd string, k apikey.Key, whole, what, out string, jsonOut bool, stdout, stderr io.Writer) int {
	info := k.Info(time.Now())
	defer func() { whole = "" }()
	if out != "" {
		if err := writeKeyFile(out, whole); err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: the key was %s but could not be written: %v; rotate it to get a new one\n", cmd, what, err)
			return 1
		}
	}
	if jsonOut {
		v := map[string]any{"key": info}
		if out == "" {
			v["secret"] = whole
		} else {
			v["file"] = out
		}
		b, _ := json.MarshalIndent(v, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	fmt.Fprintf(stderr, "key %s (%s) %s: %s\n", info.ID, info.Name, what, describeKey(info))
	if out != "" {
		fmt.Fprintf(stderr, "the key was written to %s (mode 0600); it is not shown again\n", out)
		return 0
	}
	fmt.Fprintln(stderr, "the key is shown once; store it now (agents send it as Authorization: Bearer <key>):")
	fmt.Fprintln(stdout, whole)
	return 0
}

// checkOut refuses an --out file that exists before any key is made or changed.
func checkOut(cmd, out string, stderr io.Writer) int {
	if out == "" {
		return 0
	}
	if _, err := os.Lstat(out); err == nil {
		fmt.Fprintf(stderr, "reya-browser %s: %s exists; give a new file\n", cmd, out)
		return 2
	}
	return 0
}

// writeKeyFile writes a key to a new file with mode 0600; it refuses an existing file or link.
func writeKeyFile(path, key string) error {
	f, err := osperm.CreatePrivate(path) // private from the start; refuses a link (ELOOP)
	if err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%s exists; give a new file", path)
		}
		return err
	}
	_, werr := io.WriteString(f, key+"\n")
	if err := f.Close(); werr == nil {
		werr = err
	}
	if werr != nil {
		_ = os.Remove(path)
	}
	return werr
}

func describeKey(i apikey.Info) string {
	parts := []string{i.Role}
	if i.Restrict.Front {
		parts = append(parts, "front")
	}
	if i.Expires != nil {
		parts = append(parts, "expires "+i.Expires.Local().Format(time.RFC3339))
	} else {
		parts = append(parts, "no expiry")
	}
	r := i.Restrict
	if len(r.CIDRs) > 0 {
		parts = append(parts, "from "+strings.Join(r.CIDRs, ","))
	}
	if len(r.Tools) > 0 {
		parts = append(parts, "tools "+strings.Join(r.Tools, ","))
	}
	if r.MaxSessions > 0 {
		parts = append(parts, fmt.Sprintf("at most %d session(s)", r.MaxSessions))
	}
	switch {
	case r.AnyProfile():
		parts = append(parts, "any profile")
	case len(r.Profiles) > 0:
		parts = append(parts, "profiles "+strings.Join(r.Profiles, ","))
	default:
		parts = append(parts, "throwaway sessions only")
	}
	if len(r.Secrets) > 0 {
		parts = append(parts, "secrets "+strings.Join(r.Secrets, ","))
	}
	if r.Rate > 0 {
		parts = append(parts, fmt.Sprintf("%d requests/min", r.Rate))
	}
	if r.MaxClients > 0 {
		parts = append(parts, fmt.Sprintf("at most %d client(s)", r.MaxClients))
	}
	if r.MaxStreams > 0 {
		parts = append(parts, fmt.Sprintf("at most %d stream(s)", r.MaxStreams))
	}
	return strings.Join(parts, "; ")
}

func keyList(cmd string, store *apikey.Store, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	all := fs.Bool("all", false, "include revoked and expired keys")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return flagError(cmd, err, stderr)
	}
	if fs.NArg() > 0 {
		fmt.Fprint(stderr, keyUsage)
		return 2
	}
	keys, err := store.All()
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 1
	}
	now := time.Now()
	infos := make([]apikey.Info, 0, len(keys))
	for _, k := range keys {
		if i := k.Info(now); *all || i.Status == apikey.StatusActive {
			infos = append(infos, i)
		}
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(map[string]any{"keys": infos}, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	if len(infos) == 0 {
		fmt.Fprintln(stdout, "no API keys (reya-browser key create NAME makes one)")
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSTATUS\tCREATED\tEXPIRES\tLIMITS")
	for _, i := range infos {
		exp := "-"
		if i.Expires != nil {
			exp = i.Expires.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", i.ID, i.Name, i.Status, i.Created.Local().Format("2006-01-02 15:04"), exp, describeKey(i))
	}
	_ = tw.Flush()
	return 0
}

func keyRevoke(cmd string, store *apikey.Store, running bool, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		fmt.Fprint(stderr, keyUsage)
		return 2
	}
	k, err := store.Revoke(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 1
	}
	fmt.Fprintf(stdout, "key %s (%s) revoked\n", k.ID, k.Name)
	if running {
		fmt.Fprintln(stdout, "the running service refuses it from now on, ends its clients and event streams and closes its sessions")
	}
	return 0
}

func keyRotate(cmd string, store *apikey.Store, running bool, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "write the new key to this new file (mode 0600) instead of stdout")
	jsonOut := fs.Bool("json", false, "print the key and its record as JSON")
	ref, err := splitArgs(fs, args)
	if err != nil {
		return flagError(cmd, err, stderr)
	}
	if ref == "" {
		fmt.Fprint(stderr, keyUsage)
		return 2
	}
	if code := checkOut(cmd, *out, stderr); code != 0 {
		return code
	}
	k, whole, err := store.Rotate(ref)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 1
	}
	if running && !*jsonOut {
		fmt.Fprintln(stderr, "the old secret stops working at once; event streams opened with it end, sessions stay")
	}
	return showKey(cmd, k, whole, "rotated", *out, *jsonOut, stdout, stderr)
}

// ---- key test ----

func runKeyTest(args []string, stdout, stderr io.Writer) int {
	const cmd = "key test"
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	rawURL := fs.String("url", os.Getenv(config.URLEnv), "the service's address (default REYA_BROWSER_URL)")
	keyFile := fs.String("key-file", os.Getenv(config.KeyFileEnv), "a file (mode 0600) holding the key (default REYA_BROWSER_KEY_FILE)")
	caFile := fs.String("ca", os.Getenv(config.CAFileEnv), "PEM certificates to trust besides the system's (default REYA_BROWSER_CA_FILE)")
	if err := fs.Parse(args); err != nil {
		return flagError(cmd, err, stderr)
	}
	if fs.NArg() > 0 {
		fmt.Fprint(stderr, keyUsage)
		return 2
	}
	key, err := clientKey(*keyFile)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 2
	}
	u, err := url.Parse(strings.TrimSpace(*rawURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		fmt.Fprintf(stderr, "reya-browser %s: give the service's address with --url or REYA_BROWSER_URL, such as https://browser.example.com:9333\n", cmd)
		return 2
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		if err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
			return 2
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			fmt.Fprintf(stderr, "reya-browser %s: %s holds no PEM certificate\n", cmd, *caFile)
			return 2
		}
		tc.RootCAs = pool
	}
	hc := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: tc, Proxy: http.ProxyFromEnvironment},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(u.String(), "/")+"/v1/auth", nil)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 2
	}
	req.Header.Set("Authorization", "Bearer "+key)
	key = ""
	res, err := hc.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: the service did not answer: %v\n", cmd, err)
		return 1
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			Credential string       `json:"credential"`
			Remote     bool         `json:"remote"`
			TLS        bool         `json:"tls"`
			Key        *apikey.Info `json:"key"`
		} `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &env) != nil {
		fmt.Fprintf(stderr, "reya-browser %s: the service answered %s, not as Reya Browser does\n", cmd, res.Status)
		return 1
	}
	if env.Error != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %s: %s\n", cmd, env.Error.Code, env.Error.Message)
		if env.Error.Hint != "" {
			fmt.Fprintln(stderr, env.Error.Hint)
		}
		return 1
	}
	if u.Scheme == "http" {
		fmt.Fprintln(stderr, "warning: the key went over plain HTTP")
	}
	d := env.Data
	if d.Key == nil {
		fmt.Fprintf(stdout, "signed in with the %s (remote %v, TLS %v)\n", strings.ReplaceAll(d.Credential, "_", " "), d.Remote, d.TLS)
		return 0
	}
	fmt.Fprintf(stdout, "key %s (%s) is valid: %s (remote %v, TLS %v)\n", d.Key.ID, d.Key.Name, describeKey(*d.Key), d.Remote, d.TLS)
	return 0
}

// clientKey is the key a client command uses: from the file (held to the token files' rules),
// else REYA_BROWSER_KEY.
func clientKey(file string) (string, error) {
	if file != "" {
		k, err := httpapi.ReadTokenFile(file)
		if err != nil {
			return "", err
		}
		return k, nil
	}
	if v := strings.TrimSpace(os.Getenv(config.KeyEnv)); v != "" {
		if strings.ContainsAny(v, " \t\r\n") {
			return "", errors.New("REYA_BROWSER_KEY does not hold one key")
		}
		return v, nil
	}
	return "", errors.New("no key: give --key-file, or set REYA_BROWSER_KEY_FILE or REYA_BROWSER_KEY")
}

// ---- doctor ----

// doctorRemote checks the settings for use from other machines. It reports only when any of
// them is in use (a non-loopback bind, TLS, trusted proxies, a remote token flag or an API key
// file); ok is false otherwise. It never shows a key or a digest.
func doctorRemote(cfg config.Config, dirs config.Dirs) (doctorCheck, bool) {
	srv := cfg.Server
	path := filepath.Join(dirs.Data, apikey.FileName)
	_, statErr := os.Lstat(path)
	remote := !config.IsLoopback(srv.Bind)
	if !remote && !srv.TLS() && len(srv.TrustedProxies) == 0 && !srv.AgentTokenRemote && !srv.OperatorRemote &&
		!srv.InsecureRemote && statErr != nil {
		return doctorCheck{}, false
	}
	c := doctorCheck{Name: "remote", Status: checkOK, Details: map[string]any{
		"bind": srv.Bind, "tls": srv.TLS(), "trusted_proxies": srv.TrustedProxies, "insecure_remote": srv.InsecureRemote,
		"agent_token_remote": srv.AgentTokenRemote, "operator_remote": srv.OperatorRemote, "keys_file": path}}
	var warns, fails []string
	if p := srv.TransportProblem(); p != "" {
		fails = append(fails, p)
	}
	if remote && srv.InsecureRemote && !srv.TLS() {
		warns = append(warns, "plain HTTP beyond this machine (server.insecure_remote): keys and tokens cross the network unencrypted")
	}
	if srv.AgentTokenRemote {
		warns = append(warns, "the agent token is accepted from other machines (server.agent_token_remote); API keys are revocable and scoped")
	}
	if srv.OperatorRemote {
		warns = append(warns, "the operator token is accepted from other machines (server.operator_remote)")
	}
	if srv.TLS() {
		exp, err := httpapi.CertExpiry(srv.TLSCert, srv.TLSKey)
		switch {
		case err != nil:
			fails = append(fails, err.Error())
		case time.Until(exp) <= 0:
			fails = append(fails, "the TLS certificate expired on "+exp.Format(time.DateOnly))
		case time.Until(exp) < 14*24*time.Hour:
			warns = append(warns, "the TLS certificate expires on "+exp.Format(time.DateOnly))
		default:
			c.Details["cert_expires"] = exp.Format(time.RFC3339)
		}
	}
	store := apikey.Open(path)
	if err := store.Refresh(); err != nil {
		fails = append(fails, "the API key file cannot be used, so every key is refused: "+err.Error())
	} else {
		keys, _ := store.All()
		counts := map[string]int{}
		now := time.Now()
		for _, k := range keys {
			i := k.Info(now)
			counts[i.Status]++
			if i.Status == apikey.StatusActive && i.Expires != nil && i.Expires.Sub(now) < 7*24*time.Hour {
				warns = append(warns, fmt.Sprintf("key %s (%s) expires on %s", i.ID, i.Name, i.Expires.Format(time.DateOnly)))
			}
		}
		c.Details["keys"] = counts
		if counts[apikey.StatusActive] > 0 && len(cfg.Uploads.AllowedRoots) > 0 {
			warns = append(warns, "uploads.allowed_roots applies to API keys too: their agents may upload files from those folders to pages")
		}
		if remote && counts[apikey.StatusActive] == 0 && !srv.AgentTokenRemote && !srv.OperatorRemote {
			warns = append(warns, "the service listens beyond this machine but no API key is active (reya-browser key create NAME)")
		}
	}
	switch {
	case len(fails) > 0:
		c.Status, c.Summary = checkFail, strings.Join(append(fails, warns...), "; ")
	case len(warns) > 0:
		c.Status, c.Summary = checkWarn, strings.Join(warns, "; ")
	default:
		c.Summary = fmt.Sprintf("bind %s, TLS %v, %d active API key(s)", srv.Bind, srv.TLS(), c.Details["keys"].(map[string]int)[apikey.StatusActive])
	}
	return c, true
}

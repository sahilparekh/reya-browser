package config

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
)

// EnvPrefix starts every configuration environment variable.
const EnvPrefix = "REYA_BROWSER_"

// Source is where a configuration value came from. Higher sources override lower ones:
// flags > environment > config file > built-in defaults.
type Source int

// Sources, from lowest to highest precedence.
const (
	SourceDefault Source = iota
	SourceFile
	SourceEnv
	SourceFlag
)

func (s Source) String() string {
	switch s {
	case SourceFile:
		return "file"
	case SourceEnv:
		return "env"
	case SourceFlag:
		return "flag"
	default:
		return "default"
	}
}

// Origin records where one value came from.
type Origin struct {
	Source Source
	// Name is the config file path, environment variable or flag name; empty for defaults.
	Name string
}

func (o Origin) String() string {
	if o.Name == "" {
		return o.Source.String()
	}
	return o.Source.String() + " " + o.Name
}

// Flag is a configuration value given on the command line.
type Flag struct {
	// Key is the dotted config key, e.g. "server.port".
	Key string
	// Value is the raw text, parsed like an environment variable.
	Value string
	// Name is the flag as the user typed it, e.g. "--port"; defaults to "--<key>".
	Name string
}

// Options control Load.
type Options struct {
	// Dirs are the resolved directories; the config file is Dirs.ConfigFile() unless File is set.
	Dirs Dirs
	// File, if set, is the config file to read. It must exist.
	File string
	// Home enables the macOS fallback file ~/.config/reya-browser/config.toml. Empty disables it.
	Home string
	// GOOS overrides the operating system (tests); empty means the current one.
	GOOS string
	// Getenv looks up environment variables; nil means os.Getenv.
	Getenv func(string) string
	// Environ lists the environment as KEY=value pairs, used only to warn about unknown
	// REYA_BROWSER_* variables. Nil means os.Environ when Getenv is nil, and no check otherwise.
	Environ func() []string
	// Flags are command line overrides.
	Flags []Flag
}

// Loaded is the effective configuration together with the origin of every value.
type Loaded struct {
	Config Config
	// File is the config file that was read, or "" if none was found.
	File string
	// Warnings are non-fatal problems worth showing to the user (e.g. an ignored second file).
	Warnings []string

	origins map[string]Origin
}

// Origin returns where the value for key came from.
func (l *Loaded) Origin(key string) (Origin, bool) {
	o, ok := l.origins[key]
	return o, ok
}

// Entry is one effective setting with where it came from.
type Entry struct {
	Key string
	// Value is rendered as a TOML value; secrets are masked.
	Value  string
	Origin Origin
}

// Entries lists every setting in declaration order.
func (l *Loaded) Entries() []Entry {
	root := reflect.ValueOf(&l.Config).Elem()
	var out []Entry
	for _, f := range fields() {
		v := root.FieldByIndex(f.index)
		out = append(out, Entry{Key: f.key, Value: formatValue(v, f.redact), Origin: l.origins[f.key]})
	}
	return out
}

// Keys lists every configuration key in declaration order.
func Keys() []string {
	fs := fields()
	keys := make([]string, len(fs))
	for i, f := range fs {
		keys[i] = f.key
	}
	return keys
}

// EnvName returns the environment variable that sets key.
func EnvName(key string) string {
	return EnvPrefix + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// LoadDefault loads the configuration for this machine: the OS directories, the process
// environment and the given command line overrides.
func LoadDefault(flags ...Flag) (*Loaded, error) {
	dirs, err := ResolveDirs()
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	return Load(Options{Dirs: dirs, Home: home, Flags: flags})
}

// Load builds the effective configuration: defaults, then the config file, then REYA_BROWSER_*
// environment variables, then flags. Unknown keys in the file and unknown flag keys are errors
// that name the key and suggest the closest valid one. The result is validated.
func Load(opts Options) (*Loaded, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	l := &Loaded{Config: Default(opts.Dirs), origins: map[string]Origin{}}
	byKey := map[string]field{}
	for _, f := range fields() {
		byKey[f.key] = f
		l.origins[f.key] = Origin{Source: SourceDefault}
	}
	root := reflect.ValueOf(&l.Config).Elem()

	// File.
	path, warn, err := findFile(opts, getenv)
	if err != nil {
		return nil, err
	}
	if warn != "" {
		l.Warnings = append(l.Warnings, warn)
	}
	if path != "" {
		set, err := loadFile(path, &l.Config)
		if err != nil {
			return nil, err
		}
		l.File = path
		for _, k := range set {
			l.origins[k] = Origin{Source: SourceFile, Name: path}
		}
		if slices.Contains(set, "policy.pause_on_captcha") {
			l.Warnings = append(l.Warnings, path+": policy.pause_on_captcha is no longer used and has no effect; "+
				`set walls.on_detect = "pause" to hand a session to a person when a page puts up a wall`)
		}
		if slices.Contains(set, "server.api_token") || slices.Contains(set, "server.operator_token") {
			if w := loosePermissions(path); w != "" {
				l.Warnings = append(l.Warnings, w)
			}
		}
	}

	// Environment.
	for _, f := range fields() {
		for _, name := range f.envNames() {
			raw := getenv(name)
			if raw == "" {
				continue
			}
			if err := setFromString(root.FieldByIndex(f.index), raw); err != nil {
				return nil, fmt.Errorf("environment variable %s: %s: %w", name, f.key, err)
			}
			l.origins[f.key] = Origin{Source: SourceEnv, Name: name}
			break
		}
	}
	// REYA_BROWSER_NO_UPDATE_CHECK=1 is the conventional opt-out; an explicit
	// REYA_BROWSER_UPDATE_CHECK wins over it.
	if raw := getenv(NoUpdateCheckEnv); raw != "" && getenv(EnvName("update.check")) == "" {
		if off, err := strconv.ParseBool(strings.TrimSpace(raw)); err != nil {
			return nil, fmt.Errorf("environment variable %s: %q is not true or false", NoUpdateCheckEnv, raw)
		} else if off {
			l.Config.Update.Check = false
			l.origins["update.check"] = Origin{Source: SourceEnv, Name: NoUpdateCheckEnv}
		}
	}
	environ := opts.Environ
	if environ == nil && opts.Getenv == nil {
		environ = os.Environ
	}
	if environ != nil {
		l.Warnings = append(l.Warnings, unknownEnvWarnings(environ())...)
	}

	// Flags.
	for _, fl := range opts.Flags {
		f, ok := byKey[fl.Key]
		name := fl.Name
		if name == "" {
			name = "--" + fl.Key
		}
		if !ok {
			return nil, fmt.Errorf("flag %s: %s", name, unknownKeyMessage(fl.Key))
		}
		if err := setFromString(root.FieldByIndex(f.index), fl.Value); err != nil {
			return nil, fmt.Errorf("flag %s: %s: %w", name, f.key, err)
		}
		l.origins[f.key] = Origin{Source: SourceFlag, Name: name}
	}

	if err := l.Config.Validate(); err != nil {
		return nil, l.attachOrigins(err)
	}
	return l, nil
}

// attachOrigins adds the origin of each bad value to validation errors.
func (l *Loaded) attachOrigins(err error) error {
	var list []error
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		list = j.Unwrap()
	} else {
		list = []error{err}
	}
	for _, e := range list {
		var ve *ValueError
		if errors.As(e, &ve) {
			ve.Origin = l.origins[ve.Key]
		}
	}
	return fmt.Errorf("invalid configuration:\n%w", errors.Join(list...))
}

// ConfigCandidates returns the config file paths that are tried, in order.
func ConfigCandidates(opts Options, getenv func(string) string) []string {
	paths := []string{opts.Dirs.ConfigFile()}
	osName := opts.GOOS
	if osName == "" {
		osName = goos()
	}
	if osName == "darwin" && opts.Home != "" && getenv(HomeEnv) == "" {
		alt := filepath.Join(opts.Home, ".config", appName, "config.toml")
		if alt != paths[0] {
			paths = append(paths, alt)
		}
	}
	return paths
}

func findFile(opts Options, getenv func(string) string) (path, warning string, err error) {
	if opts.File != "" {
		if _, err := os.Stat(opts.File); err != nil {
			return "", "", fmt.Errorf("config file: %w", err)
		}
		return opts.File, "", nil
	}
	var found []string
	for _, p := range ConfigCandidates(opts, getenv) {
		fi, err := os.Stat(p)
		switch {
		case err == nil && !fi.IsDir():
			found = append(found, p)
		case err == nil:
			return "", "", fmt.Errorf("config file %s is a directory", p)
		case !errors.Is(err, os.ErrNotExist):
			return "", "", fmt.Errorf("config file: %w", err)
		}
	}
	switch len(found) {
	case 0:
		return "", "", nil
	case 1:
		return found[0], "", nil
	default:
		return found[0], fmt.Sprintf("using %s; ignoring %s", found[0], strings.Join(found[1:], ", ")), nil
	}
}

// loadFile decodes a config file over cfg and returns the keys it set.
func loadFile(path string, cfg *Config) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config file: %w", err)
	}
	data = bytes.TrimPrefix(data, []byte("\uFEFF"))
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, fileError(path, err)
	}
	set, unknown := walkKeys(raw, "")
	if len(unknown) > 0 {
		lines := strictErrorLines(data)
		msgs := make([]string, len(unknown))
		for i, k := range unknown {
			loc := path
			if row, ok := lines[k]; ok {
				loc = fmt.Sprintf("%s:%d", path, row)
			}
			msgs[i] = loc + ": " + unknownKeyMessage(k)
		}
		return nil, errors.New(strings.Join(msgs, "\n"))
	}
	if problems := checkTypes(raw, ""); len(problems) > 0 {
		loc := path
		if len(problems) == 1 {
			// The decoder knows the line of the first type error.
			var de *toml.DecodeError
			var c Config
			if errors.As(toml.Unmarshal(data, &c), &de) {
				row, _ := de.Position()
				loc = fmt.Sprintf("%s:%d", path, row)
			}
		}
		for i, p := range problems {
			problems[i] = loc + ": " + p
		}
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fileError(path, err)
	}
	return set, nil
}

// walkKeys splits the keys present in a decoded TOML document into known leaf keys and unknown
// keys. A table where a value is expected (or the reverse) is left for the decoder to report.
func walkKeys(m map[string]any, prefix string) (set, unknown []string) {
	leaves, tables := knownKeys()
	for _, k := range sortedKeys(m) {
		key := prefix + k
		switch {
		case leaves[key]:
			set = append(set, key)
		case tables[key]:
			if sub, ok := m[k].(map[string]any); ok {
				s, u := walkKeys(sub, key+".")
				set = append(set, s...)
				unknown = append(unknown, u...)
			}
		default:
			unknown = append(unknown, key)
		}
	}
	return set, unknown
}

// strictErrorLines maps unknown keys to their line numbers using the TOML decoder's strict mode.
func strictErrorLines(data []byte) map[string]int {
	lines := map[string]int{}
	var c Config
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var strict *toml.StrictMissingError
	if errors.As(dec.Decode(&c), &strict) {
		for _, e := range strict.Errors {
			row, _ := e.Position()
			lines[strings.Join(e.Key(), ".")] = row
		}
	}
	return lines
}

// checkTypes compares the decoded TOML values with the setting types and describes mismatches by
// dotted key (server.port), so the decoder never reports a Go field path. Durations must be
// strings: a bare integer would otherwise decode as nanoseconds.
func checkTypes(m map[string]any, prefix string) []string {
	leaves, tables := knownKeys()
	byKey := map[string]field{}
	for _, f := range fields() {
		byKey[f.key] = f
	}
	var problems []string
	for _, k := range sortedKeys(m) {
		key, v := prefix+k, m[k]
		switch {
		case tables[key]:
			sub, ok := v.(map[string]any)
			if !ok {
				problems = append(problems, fmt.Sprintf("%s: expected a table ([%s]), got %s", key, key, tomlType(v)))
				continue
			}
			problems = append(problems, checkTypes(sub, key+".")...)
		case leaves[key]:
			if p := checkLeaf(byKey[key].typ, v); p != "" {
				problems = append(problems, key+": "+p)
			}
		}
	}
	return problems
}

var durationType = reflect.TypeFor[Duration]()

func checkLeaf(t reflect.Type, v any) string {
	want, ok := "", true
	switch {
	case t == durationType:
		if n, isInt := v.(int64); isInt {
			return fmt.Sprintf("durations are strings with a unit: write \"%dm\" or \"%ds\", not %d", n, n, n)
		}
		want = `a duration string such as "30m"`
		_, ok = v.(string)
	case isLeafType(t) || t.Kind() == reflect.String:
		want = "a string"
		_, ok = v.(string)
	case t.Kind() == reflect.Int:
		want = "an integer"
		_, ok = v.(int64)
	case t.Kind() == reflect.Bool:
		want = "true or false"
		_, ok = v.(bool)
	case t.Kind() == reflect.Float64:
		want = "a number"
		switch v.(type) {
		case int64, float64:
		default:
			ok = false
		}
	case t.Kind() == reflect.Slice:
		want = "a list of strings"
		list, isList := v.([]any)
		ok = isList
		for _, it := range list {
			if _, s := it.(string); !s {
				ok = false
			}
		}
	}
	if ok {
		return ""
	}
	return fmt.Sprintf("expected %s, got %s", want, tomlType(v))
}

func tomlType(v any) string {
	switch v.(type) {
	case string:
		return "a string"
	case int64:
		return "an integer"
	case float64:
		return "a float"
	case bool:
		return "a boolean"
	case []any:
		return "a list"
	case map[string]any:
		return "a table"
	default:
		return "a date or time"
	}
}

// loosePermissions warns when a config file holding an API token can be read by other users.
func loosePermissions(path string) string {
	fi, err := os.Stat(path)
	if goos() == "windows" {
		if err != nil || !osperm.TooOpen(path, fi, 0o044) {
			return ""
		}
		return fmt.Sprintf("%s holds an API token (server.api_token or server.operator_token) but other users can read it (its access list lets them in); keep it in your own profile folder or remove their access", path)
	}
	if err != nil || fi.Mode().Perm()&0o044 == 0 {
		return ""
	}
	return fmt.Sprintf("%s holds an API token (server.api_token or server.operator_token) but is readable by other users (mode %04o); run: chmod 600 %s",
		path, fi.Mode().Perm(), path)
}

// NoUpdateCheckEnv, when true, turns off update checks (update.check = false).
const NoUpdateCheckEnv = EnvPrefix + "NO_UPDATE_CHECK"

// extraEnv lists REYA_BROWSER_* variables that are not settings but are still meaningful.
var extraEnv = []string{HomeEnv, NoUpdateCheckEnv, EnvPrefix + "VAULT_KEY", EnvPrefix + "VAULT_KEY_FILE", EnvPrefix + "INSTALL_DIR", EnvPrefix + "REPO",
	KeyEnv, KeyFileEnv, URLEnv, CAFileEnv, ChromePathEnv, VerboseEnv}

const (
	// ChromePathEnv names the browser binary sessions use, ahead of discovery (read by
	// internal/browser as EnvChromePath).
	ChromePathEnv = EnvPrefix + "CHROME_PATH"
	// VerboseEnv, when true, logs debug details from tool commands and operator commands.
	VerboseEnv = EnvPrefix + "VERBOSE"
)

// Variables a client uses to reach a service on another machine (`reya-browser key test`).
const (
	// KeyEnv holds an API key; KeyFileEnv names a file (mode 0600) that holds one.
	KeyEnv     = EnvPrefix + "KEY"
	KeyFileEnv = EnvPrefix + "KEY_FILE"
	// URLEnv is the service's address, such as https://browser.example.com:9333.
	URLEnv = EnvPrefix + "URL"
	// CAFileEnv names a PEM file of certificates to trust for the service, besides the system's.
	CAFileEnv = EnvPrefix + "CA_FILE"
)

// unknownEnvWarnings flags REYA_BROWSER_* variables that nothing reads, which are usually typos.
func unknownEnvWarnings(environ []string) []string {
	known := slices.Clone(extraEnv)
	for _, f := range fields() {
		known = append(known, f.envNames()...)
	}
	var warnings []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, EnvPrefix) || slices.Contains(known, name) {
			continue
		}
		w := fmt.Sprintf("ignoring unknown environment variable %s", name)
		if near := closest(name, known); near != "" {
			w += fmt.Sprintf(" (did you mean %s?)", near)
		}
		warnings = append(warnings, w)
	}
	sort.Strings(warnings)
	return warnings
}

func fileError(path string, err error) error {
	var de *toml.DecodeError
	if errors.As(err, &de) {
		row, col := de.Position()
		return fmt.Errorf("%s:%d:%d: %s", path, row, col, de.Error())
	}
	return fmt.Errorf("%s: %w", path, err)
}

// unknownKeyMessage explains an unknown key and suggests the closest valid one.
func unknownKeyMessage(key string) string {
	leaves, tables := knownKeys()
	msg := fmt.Sprintf("unknown key %q", key)
	candidates := make([]string, 0, len(leaves)+len(tables))
	for k := range leaves {
		candidates = append(candidates, k)
	}
	for k := range tables {
		candidates = append(candidates, k)
	}
	sort.Strings(candidates)
	if near := closest(key, candidates); near != "" {
		msg += fmt.Sprintf(" (did you mean %q?)", near)
	}
	section, _, hasSection := cutLast(key)
	if hasSection && tables[section] {
		var names []string
		for _, k := range Keys() {
			if s, name, ok := cutLast(k); ok && s == section {
				names = append(names, name)
			}
		}
		msg += fmt.Sprintf("; valid keys in [%s]: %s", section, strings.Join(names, ", "))
	} else {
		var sections []string
		for _, k := range sortedKeys(tables) {
			if !strings.Contains(k, ".") {
				sections = append(sections, k)
			}
		}
		msg += "; valid sections: " + strings.Join(sections, ", ")
	}
	return msg
}

func cutLast(key string) (head, tail string, ok bool) {
	i := strings.LastIndexByte(key, '.')
	if i < 0 {
		return "", key, false
	}
	return key[:i], key[i+1:], true
}

// ---- reflection over Config ----

type field struct {
	key    string
	index  []int
	typ    reflect.Type
	env    string // extra environment variable name, besides the derived one
	redact string // "url": mask userinfo and query strings when shown; "proxy": mask a proxy URL's user info
}

func (f field) envNames() []string {
	names := []string{EnvName(f.key)}
	if f.env != "" {
		names = append(names, f.env)
	}
	return names
}

// fields lists every leaf setting of Config in declaration order.
func fields() []field {
	var out []field
	var walk func(t reflect.Type, prefix string, index []int)
	walk = func(t reflect.Type, prefix string, index []int) {
		for i := range t.NumField() {
			sf := t.Field(i)
			name := sf.Tag.Get("toml")
			if name == "" || name == "-" {
				continue
			}
			key := prefix + name
			idx := append(slices.Clone(index), i)
			if sf.Type.Kind() == reflect.Struct && !isLeafType(sf.Type) {
				walk(sf.Type, key+".", idx)
				continue
			}
			out = append(out, field{key: key, index: idx, typ: sf.Type, env: sf.Tag.Get("env"), redact: sf.Tag.Get("redact")})
		}
	}
	walk(reflect.TypeFor[Config](), "", nil)
	return out
}

func isLeafType(t reflect.Type) bool {
	return reflect.PointerTo(t).Implements(reflect.TypeFor[encoding.TextUnmarshaler]())
}

// knownKeys returns the set of leaf keys and the set of table keys.
func knownKeys() (leaves, tables map[string]bool) {
	leaves, tables = map[string]bool{}, map[string]bool{}
	for _, f := range fields() {
		leaves[f.key] = true
		for head, _, ok := cutLast(f.key); ok; head, _, ok = cutLast(head) {
			tables[head] = true
		}
	}
	return leaves, tables
}

// setFromString parses raw text (from the environment or a flag) into v.
// Lists are comma-separated, or a JSON array.
func setFromString(v reflect.Value, raw string) error {
	if u, ok := v.Addr().Interface().(encoding.TextUnmarshaler); ok {
		return u.UnmarshalText([]byte(raw))
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(raw)
	case reflect.Int:
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("%q is not an integer", raw)
		}
		v.SetInt(int64(n))
	case reflect.Bool:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("%q is not true or false", raw)
		}
		v.SetBool(b)
	case reflect.Float64:
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("%q is not a number", raw)
		}
		v.SetFloat(f)
	case reflect.Slice:
		items := []string{}
		trimmed := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(trimmed, "["):
			if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
				return fmt.Errorf("%q is not a JSON list of strings", raw)
			}
		case trimmed != "":
			for it := range strings.SplitSeq(trimmed, ",") {
				if it = strings.TrimSpace(it); it != "" {
					items = append(items, it)
				}
			}
		}
		v.Set(reflect.ValueOf(items))
	default:
		return fmt.Errorf("unsupported setting type %s", v.Type())
	}
	return nil
}

// formatValue renders v as a TOML value. Secrets print masked through their TextMarshaler;
// redact "url" masks the credentials in URLs, redact "proxy" the user info of a proxy URL.
func formatValue(v reflect.Value, redact string) string {
	if m, ok := v.Interface().(encoding.TextMarshaler); ok {
		b, _ := m.MarshalText()
		return tomlString(string(b))
	}
	switch v.Kind() {
	case reflect.String:
		if redact == "proxy" {
			return tomlString(proxy.MaskURL(v.String()))
		}
		return tomlString(v.String())
	case reflect.Float64:
		f := strconv.FormatFloat(v.Float(), 'f', -1, 64)
		if !strings.ContainsAny(f, ".eEn") {
			f += ".0"
		}
		return f
	case reflect.Slice:
		parts := make([]string, v.Len())
		for i := range v.Len() {
			s := v.Index(i).String()
			if redact == "url" {
				s = maskURL(s)
			}
			parts[i] = tomlString(s)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return fmt.Sprint(v.Interface())
	}
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range strings.ToValidUTF8(s, "\uFFFD") {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// maskURL hides the userinfo and query string of a URL; anything unparsable is hidden whole.
func maskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return masked
	}
	if u.User != nil {
		u.User = url.User(masked)
	}
	if u.RawQuery != "" || u.ForceQuery {
		u.RawQuery, u.ForceQuery = masked, false
	}
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// closest returns the candidate most similar to s, or "" if none is a likely typo.
func closest(s string, candidates []string) string {
	best, bestDist := "", -1
	for _, c := range candidates {
		d := editDistance(s, c)
		if _, tail, ok := cutLast(c); ok {
			// Allow a correct key in the wrong place to match by its last segment too.
			if _, stail, _ := cutLast(s); stail == tail {
				d = min(d, 1)
			}
		}
		if bestDist < 0 || d < bestDist {
			best, bestDist = c, d
		}
	}
	if bestDist < 0 || bestDist > max(2, len(s)/4) {
		return ""
	}
	return best
}

// editDistance is the Levenshtein distance between a and b, by bytes.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

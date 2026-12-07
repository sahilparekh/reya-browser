package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// The documentation's consistency, checked offline: every relative link and anchor resolves,
// every `reya-browser <command>` exists, every configuration key, error code, environment
// variable and event type named in code spans exists in docs/api/surface.json, and no private
// path or id appears.

// mdPage is one Markdown file, split into what the checks need.
type mdPage struct {
	rel     string   // slash path from the repository root
	text    string   // the whole file
	prose   []string // lines outside fenced code blocks, inline code removed
	spans   []string // inline code spans (outside fenced blocks)
	blocks  []string // lines inside fenced code blocks
	anchors map[string]bool
}

var (
	inlineCode = regexp.MustCompile("(`+)(.+?)(`+)")
	mdLink     = regexp.MustCompile(`\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	htmlAnchor = regexp.MustCompile(`<a\s+(?:id|name)="([^"]+)"`)
	heading    = regexp.MustCompile(`^(#{1,6})\s+(.*?)\s*#*\s*$`)
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("no go.mod at %s", root)
	}
	return root
}

// docFiles are the documentation files the checks cover.
func docFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, f := range []string{"README.md", "SECURITY.md", "CHANGELOG.md", "CONTRIBUTING.md", "ACCEPTABLE_USE.md"} {
		if _, err := os.Stat(filepath.Join(root, f)); err == nil {
			out = append(out, f)
		}
	}
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "gen" {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(p, ".md") {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func loadPage(root, rel string) (*mdPage, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}
	p := &mdPage{rel: rel, text: string(b), anchors: map[string]bool{}}
	fence := ""
	counts := map[string]int{}
	for _, line := range strings.Split(p.text, "\n") {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
				continue
			}
			p.blocks = append(p.blocks, line)
			continue
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fence = trimmed[:3]
			continue
		}
		for _, m := range inlineCode.FindAllStringSubmatch(line, -1) {
			if len(m[1]) == len(m[3]) {
				p.spans = append(p.spans, strings.TrimSpace(m[2]))
			}
		}
		p.prose = append(p.prose, inlineCode.ReplaceAllString(line, "CODE"))
		for _, m := range htmlAnchor.FindAllStringSubmatch(line, -1) {
			p.anchors[m[1]] = true
		}
		if m := heading.FindStringSubmatch(line); m != nil {
			s := slug(m[2])
			n := counts[s]
			counts[s]++
			if n > 0 {
				s = fmt.Sprintf("%s-%d", s, n)
			}
			p.anchors[s] = true
		}
	}
	return p, nil
}

// slug is GitHub's anchor for a heading: lower case, punctuation other than '-' and '_'
// dropped, spaces turned into '-'.
func slug(h string) string {
	h = mdLink.ReplaceAllString(h, "]") // keep a link's text, drop its target
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case r == ' ':
			b.WriteRune('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

type known struct {
	commands map[string]map[string]bool // top-level word → allowed next words (nil: any)
	codes    map[string]bool
	env      map[string]bool
	keys     map[string]bool
	tables   map[string]bool
	sections map[string]bool
	events   map[string]bool
}

func loadKnown(t *testing.T, root string) *known {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(surfacePath)))
	if err != nil {
		t.Fatalf("%v (run go run ./docs/gen)", err)
	}
	var s Surface
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	k := &known{commands: map[string]map[string]bool{}, codes: map[string]bool{}, env: map[string]bool{},
		keys: map[string]bool{}, tables: map[string]bool{}, sections: map[string]bool{}, events: map[string]bool{}}
	next := func(cmd string) map[string]bool {
		if k.commands[cmd] == nil {
			k.commands[cmd] = map[string]bool{"help": true}
		}
		return k.commands[cmd]
	}
	for _, c := range s.CLI {
		top, sub, hasSub := strings.Cut(c.Command, " ")
		m := next(top)
		for _, a := range c.Aliases {
			k.commands[a] = m
		}
		if hasSub {
			m[sub] = true
		}
	}
	for _, t := range s.Tools {
		if !t.CLICommand {
			continue // served over MCP and HTTP only: `reya-browser <tool>` does not exist
		}
		names := append([]string{t.Name}, t.Aliases...)
		var n schemaNode
		_ = json.Unmarshal(t.InputSchema, &n)
		for _, name := range names {
			m := next(name)
			if len(t.Positionals) > 0 && t.Positionals[0] == "action" {
				if a := n.Properties["action"]; a != nil {
					for _, v := range a.Enum {
						m[fmt.Sprint(v)] = true
					}
				}
				for _, h := range t.HumanActions {
					m[h] = true
				}
			} else {
				k.commands[name] = nil // its next word is a positional value, not checked
			}
		}
	}
	// Commands that take any next word (a session, a profile, a path).
	for _, c := range []string{"dashboard", "login", "mcp", "start", "stop", "status", "daemon", "doctor", "update",
		"version", "paths", "licenses", "licences", "help"} {
		k.commands[c] = nil
	}
	for _, c := range s.ErrorCodes {
		k.codes[c.Code] = true
	}
	for _, c := range s.Config {
		k.keys[c.Key] = true
		for _, e := range c.Env {
			k.env[e] = true
		}
		parts := strings.Split(c.Key, ".")
		k.sections[parts[0]] = true
		for i := 1; i < len(parts); i++ {
			k.tables[strings.Join(parts[:i], ".")] = true
		}
	}
	for _, e := range s.Env {
		k.env[e.Name] = true
	}
	for _, e := range append(append(append([]string{}, s.Events.InCode...), s.Events.Webhook...), s.Events.WebhookTest) {
		k.events[e] = true
	}
	return k
}

// otherUpperSnake are names in code spans that look like error codes but are not: variables of
// other programs and constants of the SDKs. Each must be real.
var otherUpperSnake = map[string]bool{
	"XDG_DATA_HOME": true, "XDG_CONFIG_HOME": true, "XDG_CACHE_HOME": true, "XDG_RUNTIME_DIR": true,
	"HTTPS_PROXY": true, "HTTP_PROXY": true, "NO_PROXY": true, "WAYLAND_DISPLAY": true, "CGO_ENABLED": true,
	"RETRYABLE_TOOLS": true, "ERROR_CODES": true, "TOOL_NAMES": true, "API_VERSION": true, "CLIENT_HEADER": true,
	"REYA_BROWSER_VERSION":      true, // install.sh only
	"REYA_BROWSER_BIN":          true, // the SDKs' integration tests
	"REYA_SDK_SKIP_INTEGRATION": true,
	"CODEX_HOME":                true, // MCP clients' own variables, which setup follows
	"COPILOT_HOME":              true,
}

var (
	upperSnake = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)
	envToken   = regexp.MustCompile(`\bREYA_BROWSER_[A-Z0-9_]*[A-Z0-9]\b`)
	dottedHead = regexp.MustCompile(`^([a-z][a-z_]*(?:\.[a-z][a-z0-9_]*)+)(?:$|[\s=\[":])`)
	cmdUse     = regexp.MustCompile(`(?:^|[\s(;&|$` + "`" + `])reya-browser((?:\s+[^\s` + "`" + `]+){1,2})`)
	fileExt    = map[string]bool{"json": true, "jsonl": true, "toml": true, "har": true, "zip": true, "md": true,
		"log": true, "yaml": true, "yml": true, "pem": true, "key": true, "sock": true, "plist": true, "service": true,
		"txt": true, "js": true, "sh": true, "py": true, "ts": true, "go": true, "gz": true, "csv": true, "html": true}
	privatePatterns = []*regexp.Regexp{
		regexp.MustCompile(`\b\d{2}-[A-Z]{2,}-\d{2}\b`),
		regexp.MustCompile(`(^|[^a-z])specs/`),
		regexp.MustCompile(`(^|[^a-z])refs/`),
		regexp.MustCompile(`ROADMAP`),
		regexp.MustCompile(`publisher_tokens`),
	}
)

func TestDocsLinksAndAnchors(t *testing.T) {
	root := repoRoot(t)
	pages := map[string]*mdPage{}
	files := docFiles(t, root)
	for _, f := range files {
		p, err := loadPage(root, f)
		if err != nil {
			t.Fatal(err)
		}
		pages[f] = p
	}
	anchorsOf := func(rel string) (map[string]bool, error) {
		if p := pages[rel]; p != nil {
			return p.anchors, nil
		}
		p, err := loadPage(root, rel)
		if err != nil {
			return nil, err
		}
		pages[rel] = p
		return p.anchors, nil
	}
	for _, f := range files {
		p := pages[f]
		for _, line := range p.prose {
			for _, m := range mdLink.FindAllStringSubmatch(line, -1) {
				target := m[1]
				if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
					continue
				}
				file, anchor, _ := strings.Cut(target, "#")
				rel := f
				if file != "" {
					rel = filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(f), filepath.FromSlash(file))))
					if strings.HasPrefix(rel, "../") {
						t.Errorf("%s: link %s leaves the repository", f, target)
						continue
					}
					if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
						t.Errorf("%s: link %s: %s does not exist", f, target, rel)
						continue
					}
				}
				if anchor == "" {
					continue
				}
				if !strings.HasSuffix(rel, ".md") {
					t.Errorf("%s: link %s: an anchor into a file that is not Markdown", f, target)
					continue
				}
				a, err := anchorsOf(rel)
				if err != nil {
					t.Errorf("%s: link %s: %v", f, target, err)
					continue
				}
				if !a[anchor] {
					t.Errorf("%s: link %s: %s has no heading with anchor #%s", f, target, rel, anchor)
				}
			}
		}
	}
}

func TestDocsIndexListsEveryPage(t *testing.T) {
	root := repoRoot(t)
	index, err := os.ReadFile(filepath.Join(root, "docs", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range docFiles(t, root) {
		if !strings.HasPrefix(f, "docs/") || f == "docs/README.md" {
			continue
		}
		name := strings.TrimPrefix(f, "docs/")
		if !strings.Contains(string(index), "("+name+")") && !strings.Contains(string(index), "("+name+"#") {
			t.Errorf("docs/README.md does not link %s", name)
		}
	}
}

func TestDocsNameRealThings(t *testing.T) {
	root := repoRoot(t)
	k := loadKnown(t, root)
	for _, f := range docFiles(t, root) {
		p, err := loadPage(root, f)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		at := func(s string) string { return f + ":" + strconv.Itoa(lineOf(string(raw), s)) }
		code := append(append([]string{}, p.spans...), p.blocks...)
		for _, c := range code {
			checkCommands(t, f, c, k)
			for _, e := range envToken.FindAllString(c, -1) {
				if !k.env[e] && !otherUpperSnake[e] {
					t.Errorf("%s: environment variable %s is not one the service reads", at(e), e)
				}
			}
		}
		for _, s := range p.spans {
			if upperSnake.MatchString(s) && !k.codes[s] && !k.env[s] && !otherUpperSnake[s] {
				t.Errorf("%s: `%s` is not an error code (or a known variable)", at("`"+s+"`"), s)
			}
			m := dottedHead.FindStringSubmatch(s)
			if m == nil {
				continue
			}
			name := m[1]
			parts := strings.Split(name, ".")
			if !k.sections[parts[0]] || fileExt[parts[len(parts)-1]] {
				continue
			}
			if !k.keys[name] && !k.tables[name] && !k.events[name] {
				t.Errorf("%s: unknown name `%s`: it is neither a configuration key nor an event type", at(name), name)
			}
		}
	}
}

// lineOf returns the 1-based line of the first occurrence of s in text, or 0.
func lineOf(text, s string) int {
	i := strings.Index(text, s)
	if i < 0 {
		return 0
	}
	return strings.Count(text[:i], "\n") + 1
}

// checkCommands checks every `reya-browser WORD [WORD]` in a piece of code.
func checkCommands(t *testing.T, file, code string, k *known) {
	t.Helper()
	for _, m := range cmdUse.FindAllStringSubmatch(code, -1) {
		words := strings.Fields(m[1])
		if len(words) == 0 {
			continue
		}
		first := words[0]
		if before := strings.Fields(code[:strings.Index(code, m[0])+len(m[0])-len(m[1])]); strings.Contains(code, "docker") &&
			len(before) >= 2 && (before[len(before)-2] == "exec" || before[len(before)-2] == "-T") {
			// `docker compose exec reya-browser cat …`: a compose service name, not the command.
			continue
		}
		if first == "reya-browser" {
			// `docker compose exec reya-browser reya-browser status`: the first is a service name.
			checkCommands(t, file, strings.Join(words, " "), k)
			continue
		}
		if !isWord(first) {
			continue // a flag (--version), a placeholder (<tool>) or a path
		}
		next, ok := k.commands[first]
		if !ok {
			t.Errorf("%s: `reya-browser %s` is not a command", file, first)
			continue
		}
		if next == nil || len(words) < 2 || !isWord(words[1]) {
			continue
		}
		if !next[words[1]] {
			t.Errorf("%s: `reya-browser %s %s`: %s is not a subcommand or action of %s", file, first, words[1], words[1], first)
		}
	}
}

// isWord reports whether s is a bare lower-case word (a command, subcommand or action), as
// opposed to a flag, a placeholder, a value or a path.
var bareWord = regexp.MustCompile(`^[a-z][a-z-]*$`)

func isWord(s string) bool { return bareWord.MatchString(s) }

func TestDocsHaveNoPrivateReferences(t *testing.T) {
	root := repoRoot(t)
	for _, f := range docFiles(t, root) {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			for _, re := range privatePatterns {
				if re.MatchString(line) {
					t.Errorf("%s:%d: private reference (%s): %s", f, i+1, re, strings.TrimSpace(line))
				}
			}
		}
	}
}

// The error codes are the ones sdk/gen finds, so the two generated catalogs agree.
func TestSurfaceErrorCodesMatchSDKCatalog(t *testing.T) {
	root := repoRoot(t)
	k := loadKnown(t, root)
	b, err := os.ReadFile(filepath.Join(root, "sdk", "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cat struct {
		ErrorCodes []string `json:"error_codes"`
		Tools      []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(b, &cat); err != nil {
		t.Fatal(err)
	}
	var mine []string
	for c := range k.codes {
		mine = append(mine, c)
	}
	sort.Strings(mine)
	if !slices.Equal(mine, cat.ErrorCodes) {
		t.Errorf("docs/api/surface.json and sdk/catalog.json list different error codes; run go run ./docs/gen and go run ./sdk/gen")
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Check a setup: `doctor --stealth`": "check-a-setup-doctor---stealth",
		"Chrome's sandbox":                  "chromes-sandbox",
		"What never reaches the model":      "what-never-reaches-the-model",
		"[server] and `server.port`":        "server-and-serverport",
	} {
		if got := slug(in); got != want {
			t.Errorf("slug(%q) = %q, want %q", in, got, want)
		}
	}
}

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// quoted finds the parts of a string in backticks or single quotes.
var quoted = regexp.MustCompile("`([^`]*)`|'([^']*)'")

// dottedInText finds section.key-looking names inside prose.
var dottedInText = regexp.MustCompile(`(?:^|[\s(` + "`" + `'"])([a-z][a-z_]*(?:\.[a-z][a-z0-9_]*)+)`)

// TestGoStringsNameRealThings: the string literals of the program (error messages, hints, help
// text) name only commands that exist (`reya-browser WORD [WORD]`) and, where a name starts with a
// configuration section (`browser.`, `server.` …), only configuration keys, tables or event types
// that exist. Names are checked against docs/api/surface.json, so a hint cannot send a user to a
// command or key that is not there.
func TestGoStringsNameRealThings(t *testing.T) {
	root := repoRoot(t)
	k := loadKnown(t, root)
	fset := token.NewFileSet()
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				where := filepath.ToSlash(rel) + ":" + strconv.Itoa(fset.Position(lit.Pos()).Line)
				if !strings.ContainsAny(s, " \n") {
					return true // an identifier (a notice kind, an id), not prose
				}
				// Commands are checked where a string quotes them (`…` or '…'); prose such as
				// "reya-browser supports …" is not a command line.
				for _, q := range quoted.FindAllStringSubmatch(s, -1) {
					if c := strings.TrimSpace(q[1] + q[2]); strings.HasPrefix(c, "reya-browser ") {
						checkCommands(t, where, c, k)
					}
				}
				for _, m := range dottedInText.FindAllStringSubmatchIndex(s, -1) {
					name := s[m[2]:m[3]]
					if m[3] < len(s) && (s[m[3]] == '/' || s[m[3]] == '(' || s[m[3]] == '-') {
						continue // a path, a call or a host name
					}
					parts := strings.Split(name, ".")
					if !k.sections[parts[0]] || fileExt[parts[len(parts)-1]] || looksLikeHost(parts) {
						continue
					}
					if !k.keys[name] && !k.tables[name] && !k.events[name] {
						t.Errorf("%s: unknown name `%s` in a string: it is neither a configuration key nor an event type", where, name)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// looksLikeHost reports a dotted name that is a host name (proxy.example.com), not a key.
func looksLikeHost(parts []string) bool {
	switch parts[len(parts)-1] {
	case "com", "org", "net", "io", "test", "example", "local", "internal", "dev", "app":
		return true
	}
	return false
}

package cdp

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Static checks over the whole repository. They keep banned CDP methods from
// creeping into code outside the policy, and library fingerprints out of the
// scripts we inject into pages.

// moduleRoot finds the directory holding go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// skipDir lists directories that hold no code of ours: reference material,
// build output, fixtures served to test pages, and dependencies.
func skipDir(name string) bool {
	switch name {
	case "refs", "specs", "dist", "testdata", "vendor", "node_modules":
		return true
	}
	return strings.HasPrefix(name, ".") && name != "."
}

// walkFiles calls fn for every file under root/sub with one of exts, giving
// the path relative to root with forward slashes.
func walkFiles(t *testing.T, root, sub string, exts []string, fn func(path, rel string)) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join(root, sub), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != filepath.Join(root, sub) && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if slices.Contains(exts, filepath.Ext(path)) {
			rel, _ := filepath.Rel(root, path)
			fn(path, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// methodShaped matches a string that is exactly a protocol method name. Only
// such strings are checked, so a hint or log sentence that mentions a method
// is not flagged.
var methodShaped = regexp.MustCompile(`^[A-Z][A-Za-z]+\.[a-z][A-Za-z]+$`)

// bannedNames holds what the policy bans outright (no grant, no condition):
// exact method names, plus every command of a banned domain. Commands come
// from the generated cdproto packages, so an event name such as
// "Debugger.paused" is not mistaken for a call, and a Go identifier
// (debugger.SetBreakpointByURL) resolves to its real method name
// ("Debugger.setBreakpointByUrl").
type bannedNames struct {
	exact    map[string]bool
	commands map[string]bool              // commands of the banned domains
	goNames  map[string]map[string]string // cdproto package → Go name → method
}

var (
	bannedOnce sync.Once
	banned     bannedNames
	bannedErr  error
)

func loadBannedNames(t testing.TB) bannedNames {
	t.Helper()
	bannedOnce.Do(func() { banned, bannedErr = readBannedNames() })
	if bannedErr != nil {
		t.Fatal(bannedErr)
	}
	return banned
}

func readBannedNames() (bannedNames, error) {
	b := bannedNames{exact: map[string]bool{}, commands: map[string]bool{}, goNames: map[string]map[string]string{}}
	bannedDomains := map[string]bool{}
	for _, r := range table {
		if r.Grant != 0 || r.when != nil {
			continue
		}
		if d, ok := strings.CutSuffix(r.Method, ".*"); ok {
			bannedDomains[d] = true
		} else {
			b.exact[r.Method] = true
		}
	}
	wd, _ := os.Getwd()
	for pkgName, domain := range cdprotoDomains {
		pkg, err := build.Import("github.com/chromedp/cdproto/"+pkgName, wd, 0)
		if err != nil {
			return b, fmt.Errorf("locating cdproto/%s: %w", pkgName, err)
		}
		names := map[string]string{}
		fset := token.NewFileSet()
		for _, file := range pkg.GoFiles {
			f, err := parser.ParseFile(fset, filepath.Join(pkg.Dir, file), nil, parser.SkipObjectResolution)
			if err != nil {
				return b, err
			}
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					continue
				}
				for _, spec := range gd.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, id := range vs.Names {
						goName, ok := strings.CutPrefix(id.Name, "Command")
						if !ok || i >= len(vs.Values) {
							continue
						}
						lit, ok := vs.Values[i].(*ast.BasicLit)
						if !ok || lit.Kind != token.STRING {
							continue
						}
						v, err := strconv.Unquote(lit.Value)
						if err != nil || !strings.HasPrefix(v, domain+".") {
							continue
						}
						// The generated command var has the same name
						// without the prefix: var Enable = cdp.Command{Method: CommandEnable}.
						names[id.Name], names[goName] = v, v
						if bannedDomains[domain] {
							b.commands[v] = true
						}
					}
				}
			}
		}
		if len(names) == 0 {
			return b, fmt.Errorf("no commands found in cdproto/%s", pkgName)
		}
		b.goNames[pkgName] = names
	}
	for d := range bannedDomains {
		found := false
		for m := range b.commands {
			found = found || strings.HasPrefix(m, d+".")
		}
		if !found {
			return b, fmt.Errorf("no commands found for banned domain %s; add its package to cdprotoDomains", d)
		}
	}
	return b, nil
}

// is reports whether name is a method the policy bans outright.
func (b bannedNames) is(name string) bool { return b.exact[name] || b.commands[name] }

// cdprotoDomains maps cdproto package names to protocol domain names, for
// the domains that have banned methods (every banned domain must be here).
var cdprotoDomains = map[string]string{
	"runtime": "Runtime", "debugger": "Debugger", "profiler": "Profiler",
	"heapprofiler": "HeapProfiler", "domdebugger": "DOMDebugger",
	"eventbreakpoints": "EventBreakpoints", "page": "Page", "target": "Target",
	"network": "Network",
}

type finding struct {
	pos  string
	what string
}

// lintExempt reports whether a file may name banned methods: the policy
// table itself, this package's tests (which exercise the policy), and files
// built only for the stealth control experiment.
func lintExempt(rel string, f *ast.File) bool {
	if rel == "internal/cdp/policy.go" {
		return true
	}
	if dir, file := filepath.Split(rel); dir == "internal/cdp/" && strings.HasSuffix(file, "_test.go") {
		return true
	}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:build") && strings.Contains(c.Text, "stealthcontrol") {
				return true
			}
		}
	}
	return false
}

// scanBanned reports string literals that are exactly a banned method name,
// and references to banned commands of the generated cdproto packages
// (runtime.Enable, debugger.CommandEnable, …).
func scanBanned(t testing.TB, fset *token.FileSet, f *ast.File) []finding {
	names := loadBannedNames(t)
	imports := map[string]string{} // local name → cdproto package
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		pkg, ok := strings.CutPrefix(p, "github.com/chromedp/cdproto/")
		if !ok || cdprotoDomains[pkg] == "" {
			continue
		}
		name := pkg
		if imp.Name != nil {
			name = imp.Name.Name
		}
		imports[name] = pkg
	}
	var out []finding
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BasicLit:
			if x.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(x.Value)
			if err != nil {
				return true
			}
			if methodShaped.MatchString(s) && names.is(s) {
				out = append(out, finding{fset.Position(x.Pos()).String(), "string names " + s})
			}
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			if !ok || imports[id.Name] == "" {
				return true
			}
			method := names.goNames[imports[id.Name]][x.Sel.Name]
			if method != "" && names.is(method) {
				out = append(out, finding{fset.Position(x.Pos()).String(), "uses " + id.Name + "." + x.Sel.Name + " (" + method + ")"})
			}
		}
		return true
	})
	return out
}

// TestNoBannedMethodsOutsidePolicy scans every Go file of the repository for
// banned CDP methods. The policy refuses them at run time anyway; this
// catches the mistake at review time, including in code paths tests never
// reach.
func TestNoBannedMethodsOutsidePolicy(t *testing.T) {
	root := moduleRoot(t)
	fset := token.NewFileSet()
	scanned := 0
	walkFiles(t, root, ".", []string{".go"}, func(path, rel string) {
		// Parse errors (a file another change is still editing) are left
		// to the compiler; scan whatever parsed.
		f, _ := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if f == nil || lintExempt(rel, f) {
			return
		}
		scanned++
		for _, fd := range scanBanned(t, fset, f) {
			t.Errorf("%s: %s; banned CDP methods may only appear in the policy table "+
				"(debug mode uses Session.EnableDebugDomains)", fd.pos, fd.what)
		}
	})
	if scanned == 0 {
		t.Fatal("no Go files scanned")
	}
}

func TestScanBannedFindsAllForms(t *testing.T) {
	src := `package x
import (
	"github.com/chromedp/cdproto/runtime"
	dbg "github.com/chromedp/cdproto/debugger"
	"github.com/chromedp/cdproto/page"
)
var (
	a = "Runtime.enable"
	b = "Debugger.setBreakpointByUrl"
	c = runtime.Enable
	d = dbg.CommandSetBreakpointByURL
	e = page.SetBypassCSP
	f = "Network.setCacheDisabled"
	ok1 = "Runtime.evaluate"
	ok2 = runtime.Evaluate
	ok3 = "Runtime.enabled"
	ok4 = page.Enable
	ok5 = "Debugger.paused"
	ok6 = dbg.Paused
	ok7 = "pages can detect Runtime.enable"
)`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := scanBanned(t, fset, f)
	if len(got) != 6 {
		t.Fatalf("found %d, want 6: %+v", len(got), got)
	}
}

// jsMarkers are strings that must never appear in a script we inject: a
// sourceURL names the script in stack traces, and the rest are names that
// detectors look for (our own name, other automation libraries'
// globals, the chromedriver cdc_ prefix).
var jsMarkers = regexp.MustCompile(`(?i)sourceURL|reya|__playwright|__puppeteer|cdc_`)

// Test 01-POL-03: no embedded script carries a banned marker. JavaScript
// files under internal/ are the scripts we inject (the dashboard and API UI
// are served to people, not injected, and are skipped); Go string literals
// outside tests must not carry a sourceURL comment either, since inline
// scripts live there too.
func TestEmbeddedScriptsHygiene(t *testing.T) {
	root := moduleRoot(t)
	jsFiles := 0
	walkFiles(t, root, "internal", []string{".js", ".mjs"}, func(path, rel string) {
		if strings.HasPrefix(rel, "internal/dashboard/") || strings.HasPrefix(rel, "internal/api/") {
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		jsFiles++
		for _, line := range scanJS(string(b)) {
			t.Errorf("%s:%s", rel, line)
		}
	})

	fset := token.NewFileSet()
	goFiles := 0
	walkFiles(t, root, "internal", []string{".go"}, func(path, rel string) {
		if strings.HasSuffix(rel, "_test.go") || rel == "internal/cdp/policy.go" {
			return
		}
		f, _ := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if f == nil {
			return
		}
		goFiles++
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			// Unquote so escapes such as \v are seen as the characters
			// V8 would see; the policy's own regex decides.
			v, err := strconv.Unquote(lit.Value)
			if err != nil {
				v = lit.Value
			}
			if sourceURLMarker.MatchString(v) {
				t.Errorf("%s: string literal carries a sourceURL comment", fset.Position(lit.Pos()))
			}
			return true
		})
	})
	if goFiles == 0 {
		t.Fatal("no Go files scanned")
	}
	t.Logf("scanned %d JavaScript and %d Go files", jsFiles, goFiles)
}

// scanJS returns "line: marker" for every marker in src.
func scanJS(src string) []string {
	var out []string
	for i, line := range strings.Split(src, "\n") {
		for _, m := range jsMarkers.FindAllString(line, -1) {
			out = append(out, strconv.Itoa(i+1)+": "+m)
		}
	}
	return out
}

func TestScanJSFindsMarkers(t *testing.T) {
	src := "const a = 1;\n//# sourceURL=x.js\nwindow.__playwright_x = 1; window.cdc_abc = 2;\n// REYA helper\n"
	if got := scanJS(src); len(got) != 4 {
		t.Fatalf("found %v, want 4 markers", got)
	}
	if got := scanJS("document.querySelectorAll('a').length\n"); len(got) != 0 {
		t.Fatalf("false positive: %v", got)
	}
}

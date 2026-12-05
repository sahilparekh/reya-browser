package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// Generation is deterministic, and the catalog lists exactly the tools a served registry lists,
// on the schemas it serves them with.
func TestGenerateIsDeterministicAndMatchesTheServedRegistry(t *testing.T) {
	root := repoRoot(t)
	a, err := generate(root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := generate(root)
	if err != nil {
		t.Fatal(err)
	}
	for p := range a {
		if !bytes.Equal(a[p], b[p]) {
			t.Errorf("%s differs between two runs", p)
		}
	}
	var cat struct {
		API   int `json:"api"`
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
		ErrorCodes []string `json:"error_codes"`
	}
	if err := json.Unmarshal(a["sdk/catalog.json"], &cat); err != nil {
		t.Fatal(err)
	}
	specs, err := served()
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Tools) != len(specs) || cat.API != 1 {
		t.Fatalf("catalog has %d tools (api %d), the served registry %d", len(cat.Tools), cat.API, len(specs))
	}
	for i, s := range specs {
		want, _ := json.Marshal(s.Schema())
		if cat.Tools[i].Name != s.Name || !jsonEqual(t, cat.Tools[i].InputSchema, want) {
			t.Errorf("tool %d: catalog %s, served %s", i, cat.Tools[i].Name, s.Name)
		}
		if s.Planned {
			t.Errorf("%s is listed but not built", s.Name)
		}
	}
	codes := map[string]bool{}
	for _, c := range cat.ErrorCodes {
		codes[c] = true
	}
	for _, c := range []string{"INVALID_PARAMS", "STALE_REF", "CLIENT_UNKNOWN", "SESSION_NOT_FOUND", "SECRET_UNKNOWN"} {
		if !codes[c] {
			t.Errorf("error code %s is missing", c)
		}
	}
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	xb, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return bytes.Equal(xb, yb)
}

// Every parameter of every served tool reaches both languages, under its JSON name (Python
// renames reserved words).
func TestEveryParameterIsGenerated(t *testing.T) {
	files, err := generate(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	py := string(files["sdk/python/src/reya_browser/_generated.py"])
	ts := string(files["sdk/typescript/src/generated.ts"])
	specs, err := served()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range specs {
		if !strings.Contains(py, "    def "+s.Name+"(") || !strings.Contains(py, "    async def "+s.Name+"(") {
			t.Errorf("python: no method %s", s.Name)
		}
		if !strings.Contains(ts, "  "+s.Name+"(params") {
			t.Errorf("typescript: no method %s", s.Name)
		}
		for name := range s.Schema().Properties {
			if !strings.Contains(py, `"`+name+`": `+pyName(name)) {
				t.Errorf("python: %s.%s is not sent", s.Name, name)
			}
			if !strings.Contains(ts, "  "+tsKey(name)+"?:") && !strings.Contains(ts, "  "+tsKey(name)+":") {
				t.Errorf("typescript: %s.%s has no field", s.Name, name)
			}
		}
	}
	if !strings.Contains(py, "for_: Literal[") || !strings.Contains(py, `"for": for_`) {
		t.Error("python: wait's for is not renamed for_")
	}
}

// A parameter named like an argument every generated method takes is refused, not shadowed.
func TestReservedParameterNamesAreRefused(t *testing.T) {
	sp := &spec{Tools: []*tool{{Name: "x", Params: []field{{Name: "timeout", Type: &typ{Kind: kInt}}}}}}
	if _, err := python(sp); err == nil || !strings.Contains(err.Error(), "reserves") {
		t.Fatalf("err %v", err)
	}
}

// Nested objects are named after the Go types that declare them.
func TestNestedObjectsKeepTheirGoNames(t *testing.T) {
	sp, ok := tools.Lookup("network")
	if !ok {
		t.Fatal("no network tool")
	}
	tl, err := buildTool(sp)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range tl.Objects {
		names = append(names, o.Name)
	}
	if strings.Join(names, ",") != "NetworkFilter,NetworkRoute" {
		t.Fatalf("objects %v", names)
	}
}

// -check reports missing or changed files and writes nothing; a plain run writes them, after
// which -check passes.
func TestCheckModeReportsStaleFiles(t *testing.T) {
	repo := repoRoot(t)
	root := t.TempDir()
	if err := os.Symlink(filepath.Join(repo, "internal"), filepath.Join(root, "internal")); err != nil {
		t.Fatal(err)
	}
	license, err := os.ReadFile(filepath.Join(repo, "LICENSE"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "LICENSE"), license, 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"-check", "-root", root}, &out, &errb); code != 1 || strings.Count(errb.String(), "out of date") != 5 {
		t.Fatalf("check on an empty tree: code %d, stderr %q", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(root, "sdk")); !os.IsNotExist(err) {
		t.Fatal("-check wrote files")
	}
	if code := run([]string{"-root", root}, &out, &errb); code != 0 {
		t.Fatalf("generate: code %d, stderr %q", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"-check", "-root", root}, &out, &errb); code != 0 {
		t.Fatalf("check after generating: code %d, stderr %q", code, errb.String())
	}
	p := filepath.Join(root, "sdk", "typescript", "src", "generated.ts")
	if err := os.WriteFile(p, []byte("// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"-check", "-root", root}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "generated.ts is out of date") {
		t.Fatalf("check after an edit: code %d, stderr %q", code, errb.String())
	}
}

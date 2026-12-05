package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Review tests: each documents a defect found in an independent review, now fixed; they guard
// against it coming back.

func reviewSpec(tl *tool, codes ...errorCode) *spec {
	return &spec{API: 1, ClientHeader: "X-Reya-Client", Tools: []*tool{tl}, Codes: codes}
}

// A name that is not an identifier must stop generation, not be written into code. Strings
// (descriptions, enum values) are quoted; names are not.
func TestReviewHostileNamesAreRefused(t *testing.T) {
	payload := "x: int = 0, y=__import__('os').system('id')"
	cases := map[string]*spec{
		"parameter name": reviewSpec(&tool{Name: "open", Params: []field{{Name: payload, Type: &typ{Kind: kString}}}}),
		"tool name":      reviewSpec(&tool{Name: "open(self): pass\n    def evil", Params: nil}),
		"error code":     reviewSpec(&tool{Name: "open"}, errorCode{Code: "OK = 1\nimport os #"}),
	}
	for name, sp := range cases {
		py, perr := python(sp)
		ts, terr := typescript(sp)
		if perr == nil && (strings.Contains(string(py), "import os") || strings.Contains(string(py), "__import__") || strings.Contains(string(py), "def evil")) {
			t.Errorf("python: a hostile %s was written into the generated code", name)
		}
		if terr == nil && (strings.Contains(string(ts), "import os") || strings.Contains(string(ts), "evil")) {
			t.Errorf("typescript: a hostile %s was written into the generated code", name)
		}
	}
}

// A nested parameter object's key that is a Python keyword must be renamed or emitted in a form
// that parses (the class-based TypedDict syntax cannot declare it).
func TestReviewNestedKeywordKeyIsNotEmittedAsAClassAttribute(t *testing.T) {
	obj := &object{Name: "Step", Fields: []field{{Name: "from", Required: true, Type: &typ{Kind: kString}}}}
	tl := &tool{Name: "batch", Objects: []*object{obj},
		Params: []field{{Name: "steps", Required: true, Type: &typ{Kind: kArray, Elem: &typ{Kind: kObject, Object: obj}}}}}
	py, err := python(reviewSpec(tl))
	if err != nil {
		return
	}
	if strings.Contains(string(py), "\n    from: str") {
		t.Error("python: `from: str` is a syntax error inside a class body")
	}
}

// The functional TypedDict a keyword key needs keeps the JSON key and quotes its type.
func TestNestedKeywordKeyUsesTheFunctionalSyntax(t *testing.T) {
	obj := &object{Name: "Step", Fields: []field{
		{Name: "from", Required: true, Type: &typ{Kind: kString}},
		{Name: "to", Type: &typ{Kind: kString}},
		{Name: "class", Type: &typ{Kind: kInt}},
	}}
	tl := &tool{Name: "batch", Objects: []*object{obj},
		Params: []field{{Name: "steps", Required: true, Type: &typ{Kind: kArray, Elem: &typ{Kind: kObject, Object: obj}}}}}
	py, err := python(reviewSpec(tl))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"_StepRequired = TypedDict(\"_StepRequired\", {\n    \"from\": \"str\",\n})",
		"_StepOptional = TypedDict(\"_StepOptional\", {\n    \"to\": \"str\",\n    \"class\": \"int\",\n}, total=False)",
		"class Step(_StepRequired, _StepOptional):",
	} {
		if !strings.Contains(string(py), want) {
			t.Errorf("python: no %q", want)
		}
	}
}

// TypeScript string literals use JSON escapes, which JavaScript reads the same way.
func TestTypeScriptStringsAreJavaScript(t *testing.T) {
	if got := tsStr("a\a\x00\u2028\U0001F600\"<"); got != "\"a\\u0007\\u0000\\u2028\U0001F600\\\"<\"" {
		t.Errorf("tsStr: %q", got)
	}
}

// A tool named like a client method would shadow it.
func TestToolNamedLikeAClientMethodIsRefused(t *testing.T) {
	if _, err := python(reviewSpec(&tool{Name: "close"})); err == nil {
		t.Error("python: a tool named close was generated")
	}
	if _, err := typescript(reviewSpec(&tool{Name: "stream_events"})); err == nil {
		t.Error("typescript: a tool named stream_events was generated")
	}
}

// Error codes are read by name only: a comment changing does not change the generated files, and
// a file that does not parse is named in a clear error.
func TestErrorCodesIgnoreCommentsAndNameBrokenFiles(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "thing")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := func(doc string) string {
		return "package thing\n\nimport \"x/action\"\n\nconst (\n\t// " + doc + "\n\tCodeA action.Code = \"THING_A\"\n\tCodeB action.Code = \"THING_B\" // " + doc + "\n)\n"
	}
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("codes.go", src("one wording"))
	a, err := errorCodes(root)
	if err != nil {
		t.Fatal(err)
	}
	write("codes.go", src("another wording entirely"))
	b, err := errorCodes(root)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) || len(a) != 2 || a[0].Code != "THING_A" {
		t.Fatalf("codes %v then %v", a, b)
	}
	write("broken.go", "package thing\n\nfunc (\n")
	_, err = errorCodes(root)
	if err == nil || !strings.Contains(err.Error(), filepath.Join("internal", "thing", "broken.go")) || !strings.Contains(err.Error(), "does not parse") {
		t.Fatalf("err %v", err)
	}
}

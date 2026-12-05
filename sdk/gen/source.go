package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// ---- the result envelope ----

// envelope returns the result envelope's types, from the Go types the service encodes: Result
// first, then the types it refers to.
func envelope(root string) ([]*object, error) {
	docs, err := structDocs(filepath.Join(root, "internal", "tools"), filepath.Join(root, "internal", "action"))
	if err != nil {
		return nil, err
	}
	var objs []*object
	var conv func(t reflect.Type) (*typ, error)
	named := map[reflect.Type]*object{}
	conv = func(t reflect.Type) (*typ, error) {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		switch {
		case t == reflect.TypeFor[[]byte]():
			return &typ{Kind: kString, Base64: true}, nil
		case t.Kind() == reflect.Interface:
			return &typ{Kind: kAny}, nil
		}
		switch t.Kind() {
		case reflect.String:
			return &typ{Kind: kString}, nil
		case reflect.Bool:
			return &typ{Kind: kBool}, nil
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return &typ{Kind: kInt}, nil
		case reflect.Float32, reflect.Float64:
			return &typ{Kind: kNumber}, nil
		case reflect.Slice:
			e, err := conv(t.Elem())
			if err != nil {
				return nil, err
			}
			return &typ{Kind: kArray, Elem: e}, nil
		case reflect.Struct:
			if o := named[t]; o != nil {
				return &typ{Kind: kObject, Object: o}, nil
			}
			name := t.Name()
			if t == reflect.TypeFor[action.Error]() {
				name = "ErrorInfo" // "Error" is taken by each language's own error type
			}
			o := &object{Name: name}
			named[t] = o
			objs = append(objs, o)
			for _, f := range reflect.VisibleFields(t) {
				if f.Anonymous || !f.IsExported() {
					continue
				}
				tag := f.Tag.Get("json")
				jn, opts, _ := strings.Cut(tag, ",")
				if jn == "-" {
					continue
				}
				if jn == "" {
					jn = f.Name
				}
				ft, err := conv(f.Type)
				if err != nil {
					return nil, fmt.Errorf("%s.%s: %w", t.Name(), f.Name, err)
				}
				optional := strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero")
				o.Fields = append(o.Fields, field{Name: jn, Type: ft, Required: !optional,
					Doc: docs[path.Base(t.PkgPath())+"."+t.Name()+"."+f.Name]})
			}
			return &typ{Kind: kObject, Object: o}, nil
		}
		return nil, fmt.Errorf("unsupported Go type %s", t)
	}
	if _, err := conv(reflect.TypeFor[tools.Result]()); err != nil {
		return nil, err
	}
	// The image rides beside the envelope's own fields (it is added after masking, see
	// tools.AppendImageJSON), so it is not in Result's JSON tags.
	img, err := conv(reflect.TypeFor[tools.Image]())
	if err != nil {
		return nil, err
	}
	objs[0].Fields = append(objs[0].Fields, field{Name: "image", Type: img,
		Doc: "Inline image content (a screenshot): its MIME type and base64 data."})
	return objs, nil
}

// structDocs reads the doc comments of struct fields in the given package directories, keyed
// "package.Type.Field", on one line.
func structDocs(dirs ...string) (map[string]string, error) {
	out := map[string]string{}
	for _, dir := range dirs {
		fset := token.NewFileSet()
		entries, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			return nil, err
		}
		for _, path := range entries {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if err != nil {
				return nil, err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				ts, ok := n.(*ast.TypeSpec)
				if !ok {
					return true
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					return false
				}
				for _, fl := range st.Fields.List {
					doc := commentText(fl.Doc)
					if doc == "" {
						doc = commentText(fl.Comment)
					}
					for _, n := range fl.Names {
						if doc != "" {
							out[f.Name.Name+"."+ts.Name.Name+"."+n.Name] = doc
						}
					}
				}
				return false
			})
		}
	}
	return out, nil
}

func commentText(g *ast.CommentGroup) string {
	if g == nil {
		return ""
	}
	return strings.Join(strings.Fields(g.Text()), " ")
}

// ---- error codes ----

// errorCode is one stable error code the service can answer with. Only its name is generated:
// comments and docs elsewhere in the service never make the generated files stale.
type errorCode struct {
	Code string
}

// errorCodes collects the names of the error codes declared in the service's packages: every
// string constant of type action.Code. Comments are not read.
func errorCodes(root string) ([]errorCode, error) {
	byCode := map[string]bool{}
	dir := filepath.Join(root, "internal")
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "testdata" || strings.HasPrefix(n, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			rel, _ := filepath.Rel(root, path)
			return fmt.Errorf("cannot read the error codes: %s does not parse (fix the Go source, then rerun): %w", rel, err)
		}
		inAction := f.Name.Name == "action"
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				if !isCodeType(vs.Type, inAction) || len(vs.Values) != len(vs.Names) {
					continue
				}
				for i := range vs.Names {
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					if code, err := strconv.Unquote(lit.Value); err == nil && code != "" {
						byCode[code] = true
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]errorCode, 0, len(byCode))
	for c := range byCode {
		out = append(out, errorCode{Code: c})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out, nil
}

func isCodeType(e ast.Expr, inAction bool) bool {
	switch t := e.(type) {
	case *ast.SelectorExpr:
		x, ok := t.X.(*ast.Ident)
		return ok && x.Name == "action" && t.Sel.Name == "Code"
	case *ast.Ident:
		return inAction && t.Name == "Code"
	}
	return false
}

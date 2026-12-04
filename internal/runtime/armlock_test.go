package runtime

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// armMuMemoryOnly are the calls allowed while armMu is held: they read or change memory only
// (the marks, the counter of secrets' last checks), never the browser.
var armMuMemoryOnly = map[string]bool{
	"Lock": true, "Unlock": true,
	"empty":         true, // taintSet.empty
	"secretVerdict": true, // the marks against sites already read
	"apply":         true, // pending.apply: marks already worked out
	"applyEval":     true, // the same, and the route hold
}

// armMuHolders are the functions expected to take armMu.
var armMuHolders = []string{"armed", "armGeneration", "EvalBegin", "beforeChange"}

// While armMu is held, nothing calls the browser: a page held up at a route (its request waits
// for beforeChange) cannot hold up a secret's last check before its first character, nor the
// reverse, and no call made under the lock can wait on a page. Every call made between taking
// armMu and letting it go is one of armMuMemoryOnly, and every function that takes it is known.
func TestArmMuHeldOnlyForMemory(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	takers := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				return true
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if b, ok := n.(*ast.BlockStmt); ok {
					checkArmBlock(t, fset, fn.Name.Name, b, takers)
				}
				return true
			})
			return false
		})
	}
	for _, h := range armMuHolders {
		if !takers[h] {
			t.Errorf("%s no longer takes armMu: update this test", h)
		}
		delete(takers, h)
	}
	for h := range takers {
		t.Errorf("%s takes armMu: check it holds it for memory only, then add it to this test", h)
	}
}

// checkArmBlock checks the statements of one block from each armMu.Lock() to the next
// armMu.Unlock() (or the end of the block when the unlock is deferred).
func checkArmBlock(t *testing.T, fset *token.FileSet, fn string, b *ast.BlockStmt, takers map[string]bool) {
	held := false
	for _, st := range b.List {
		if isArmCall(st, "Lock") {
			held = true
			takers[fn] = true
			continue
		}
		if isArmCall(st, "Unlock") {
			held = false
			continue
		}
		if d, ok := st.(*ast.DeferStmt); ok && isArmExpr(d.Call, "Unlock") {
			continue // held to the end of the block
		}
		if !held {
			continue
		}
		ast.Inspect(st, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := ""
			switch f := c.Fun.(type) {
			case *ast.SelectorExpr:
				name = f.Sel.Name
			case *ast.Ident:
				name = f.Name
			}
			if !armMuMemoryOnly[name] {
				t.Errorf("%s: %s calls %s while armMu is held", fset.Position(c.Pos()), fn, name)
			}
			return true
		})
	}
}

func isArmCall(st ast.Stmt, method string) bool {
	e, ok := st.(*ast.ExprStmt)
	return ok && isArmExpr(e.X, method)
}

func isArmExpr(x ast.Expr, method string) bool {
	c, ok := x.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return false
	}
	inner, ok := sel.X.(*ast.SelectorExpr)
	return ok && inner.Sel.Name == "armMu"
}

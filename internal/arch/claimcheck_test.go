package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// claimCheck is the name of the check every remote push/tag claim passes.
const claimCheck = "CheckClaim"

// isEngineRun reports a call that starts a build: <x>.Engine.Execute or
// <x>.Engine.RunScheduled.
func isEngineRun(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Execute" && sel.Sel.Name != "RunScheduled") {
		return false
	}
	switch x := sel.X.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == "Engine"
	case *ast.Ident:
		return x.Name == "Engine"
	}
	return false
}

// calledName is the function or method name a call or reference names.
func calledName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.Ident:
		return x.Name
	}
	return ""
}

// funcDecls indexes a package's functions and methods by name.
func funcDecls(files []*ast.File) map[string]*ast.FuncDecl {
	out := map[string]*ast.FuncDecl{}
	for _, f := range files {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				out[fn.Name.Name] = fn
			}
		}
	}
	return out
}

// guards are the functions that call the claim check, directly or through
// another guard.
func guards(decls map[string]*ast.FuncDecl) map[string]bool {
	g := map[string]bool{claimCheck: true}
	for changed := true; changed; {
		changed = false
		for name, fn := range decls {
			if g[name] {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && g[calledName(call.Fun)] {
					g[name], changed = true, true
				}
				return !g[name]
			})
		}
	}
	return g
}

// guardedBefore reports a call to a guard in fn before pos.
func guardedBefore(fn *ast.FuncDecl, pos token.Pos, g map[string]bool) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && call.Pos() < pos && g[calledName(call.Fun)] {
			found = true
		}
		return !found
	})
	return found
}

// references are the positions in other functions where name is called or
// taken as a value (a handler registered with a mux).
func references(decls map[string]*ast.FuncDecl, name string) map[string][]token.Pos {
	out := map[string][]token.Pos{}
	for caller, fn := range decls {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if x.Sel.Name == name {
					out[caller] = append(out[caller], x.Pos())
				}
			case *ast.Ident:
				if x.Name == name && (x.Obj == nil || x.Obj.Kind == ast.Fun) {
					out[caller] = append(out[caller], x.Pos())
				}
			}
			return true
		})
	}
	return out
}

// claimViolations lists every path from an entry point of a remote surface
// to the engine that does not pass a guard first. Position-ordered within a
// function: the guard must come before the call that leads on, which is how
// every surface here is written (check, return on error, then build).
func claimViolations(files []*ast.File) []string {
	decls := funcDecls(files)
	g := guards(decls)
	seen := map[string]bool{}
	var out []string
	var walk func(name string, pos token.Pos, path []string)
	walk = func(name string, pos token.Pos, path []string) {
		path = append(path, name)
		if guardedBefore(decls[name], pos, g) {
			return
		}
		refs := references(decls, name)
		delete(refs, name)
		if len(refs) == 0 {
			if p := strings.Join(path, " <- "); !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
			return
		}
		for caller, positions := range refs {
			if len(path) > len(decls) {
				continue // a cycle: no new caller to learn from
			}
			for _, p := range positions {
				walk(caller, p, path)
			}
		}
	}
	for name, fn := range decls {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && isEngineRun(call) {
				walk(name, call.Pos(), nil)
			}
			return true
		})
	}
	return out
}

// engineCallers lists the non-test files under dir, relative to it, that
// call the engine.
func engineCallers(t *testing.T, dir string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && isEngineRun(call) {
				rel, _ := filepath.Rel(dir, path)
				out[rel] = true
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

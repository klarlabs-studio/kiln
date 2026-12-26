package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// --replace-unproven moves a release's published tags, so it is the
// operator's alone, typed for one run (#374): no setting, no pipeline file,
// and nothing a box runs by itself (watch, the daemon, a schedule) sets it.
// The only code that fills the engine's ReplaceUnproven is kiln run's flag.
func TestOnlyKilnRunsFlagSetsReplaceUnproven(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	allowed := filepath.Join("internal", "interfaces", "cli", "run.go")
	var setters []string
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if id, ok := n.Key.(*ast.Ident); ok && id.Name == "ReplaceUnproven" && rel != allowed {
					setters = append(setters, rel)
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "ReplaceUnproven" && rel != allowed {
						setters = append(setters, rel)
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(setters) > 0 {
		t.Errorf("ReplaceUnproven is set outside kiln run's flag (%s): %v", allowed, setters)
	}
}

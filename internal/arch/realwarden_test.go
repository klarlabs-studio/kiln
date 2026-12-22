package arch

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// #329: CI runs the tests scripts/real-warden-tests.txt lists against the
// pinned warden, and fails if one skips. A real-warden test missing from
// the list would never run anywhere; one listed that no longer exists
// would fail the job for a reason nobody reads. So the list is exactly the
// test functions that read KILN_TEST_WARDEN or KILN_TEST_OLD_WARDEN.
func TestTheRealWardenListNamesEveryRealWardenTest(t *testing.T) {
	root := filepath.Join("..", "..")
	var found []string
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && strings.HasPrefix(fn.Name.Name, "Test") && readsTestWarden(fn) {
				found = append(found, "./"+filepath.ToSlash(rel)+" "+fn.Name.Name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	listed := realWardenList(t, filepath.Join(root, "scripts", "real-warden-tests.txt"))
	slices.Sort(found)
	slices.Sort(listed)
	for _, f := range found {
		if !slices.Contains(listed, f) {
			t.Errorf("%s reads KILN_TEST_WARDEN but is not in scripts/real-warden-tests.txt: CI would never run it", f)
		}
	}
	for _, l := range listed {
		if !slices.Contains(found, l) {
			t.Errorf("scripts/real-warden-tests.txt lists %s, which is not a test reading KILN_TEST_WARDEN", l)
		}
	}
}

// readsTestWarden says whether fn calls os.Getenv with either variable.
func readsTestWarden(fn *ast.FuncDecl) bool {
	reads := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Getenv" {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok {
			name, _ := strconv.Unquote(lit.Value)
			reads = reads || name == "KILN_TEST_WARDEN" || name == "KILN_TEST_OLD_WARDEN"
		}
		return true
	})
	return reads
}

// realWardenList is the list's "<package> <test>" entries.
func realWardenList(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // the repository's own file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []string
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) > 3 || (len(fields) == 3 && fields[2] != "needs-510" && fields[2] != "known-linux-gap-345") ||
			len(fields) < 2 {
			t.Errorf("scripts/real-warden-tests.txt: %q is not <package> <test> [needs-510 | known-linux-gap-345]", scan.Text())
			continue
		}
		out = append(out, fields[0]+" "+fields[1])
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

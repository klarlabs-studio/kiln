package arch

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// #228, #141: every git kiln starts goes through execx, which turns off
// hooks, fsmonitor, replace refs and grafts. A git started any other way
// would read a box clone an untrusted run could have written, unhardened.
func TestGitRunsOnlyThroughExecx(t *testing.T) {
	direct := regexp.MustCompile(`exec\.Command(Context)?\([^)]*"git"`)
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		slash := filepath.ToSlash(path)
		if !strings.HasSuffix(slash, ".go") || strings.HasSuffix(slash, "_test.go") ||
			strings.Contains(slash, "/internal/infrastructure/execx/") || strings.Contains(slash, "/internal/gittest/") {
			return nil
		}
		raw, err := os.ReadFile(path) //nolint:gosec // the repository's own source
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if direct.MatchString(line) {
				t.Errorf("%s:%d starts git outside execx: %s", slash, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

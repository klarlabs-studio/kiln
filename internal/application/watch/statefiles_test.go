package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Review of #251 (follow-up): the box's own state files are written the way
// the ledger is, to a fresh temporary file renamed into place. A link at the
// file, or at a fixed temporary name beside it, is replaced, never written
// through, and nothing is left behind.
func TestStateFilesAreReplacedNeverWrittenThrough(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		file string
		save func(dir string) error
	}{
		"discovered": {DiscoveredFile, func(dir string) error {
			d := discoveries{}
			d.first(Job{Ref: "refs/heads/main", SHA: "abc"}, now)
			return d.save(dir, now)
		}},
		"baseline": {BaselineFile, func(dir string) error {
			return SaveBaseline(dir, &Baseline{Recorded: now})
		}},
	} {
		for _, at := range []string{"", ".tmp"} {
			t.Run(name+" link at the file"+at, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, tc.file)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				outside := filepath.Join(t.TempDir(), "elsewhere")
				if err := os.WriteFile(outside, []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, path+at); err != nil {
					t.Fatal(err)
				}
				if err := tc.save(dir); err != nil {
					t.Fatal(err)
				}
				if raw, _ := os.ReadFile(outside); string(raw) != "untouched" { //nolint:gosec // test
					t.Errorf("wrote through the link: %q", raw)
				}
				if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
					t.Errorf("%s is not a regular file after the save: %v", tc.file, err)
				}
				entries, _ := os.ReadDir(filepath.Dir(path))
				for _, e := range entries {
					if n := e.Name(); n != filepath.Base(path) && n != filepath.Base(path)+at {
						t.Errorf("left %s behind", n)
					}
				}
			})
		}
	}
}

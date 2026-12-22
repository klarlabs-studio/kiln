package worktree

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/freshcache"
)

// A publish killed before it could remove its fresh caches leaves them in
// the temporary directory. Reap collects them under the same age rule as a
// worktree, read-only module directories included, and never follows a link
// out of them.
func TestReapCollectsAKilledPublishsFreshCaches(t *testing.T) {
	ownTemp(t)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "x\n")

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("k"), 0o444); err != nil {
		t.Fatal(err)
	}
	makeSet := func(age time.Duration) string {
		s, err := freshcache.New("")
		if err != nil {
			t.Fatal(err)
		}
		mod := filepath.Join(s.Root, "go-mod", "m@v1")
		if err := os.MkdirAll(mod, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mod, "m.go"), nil, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(mod, "out")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(mod, 0o555); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(s.Root, when, when); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s.Root
	}
	stale, recent := makeSet(48*time.Hour), makeSet(time.Minute)

	if _, err := Reap(t.Context(), execx.NewSystem(), repo.Dir, ReapAfter); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Errorf("the stale set survived: %v", err)
	}
	if _, err := os.Lstat(recent); err != nil {
		t.Errorf("a recent set, likely a running publish's, was removed: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(outside, "keep")); err != nil || fi.Mode().Perm() != 0o444 {
		t.Errorf("the link's target was touched: %v", err)
	}
}

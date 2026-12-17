package gitguard

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func finish(t *testing.T, g *Guard, repo string, plant func()) []string {
	t.Helper()
	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	plant()
	changed, err := w.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return changed
}

func isRegular(t *testing.T, path string) bool {
	t.Helper()
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// A dangling symlink is something, not nothing: os.Stat called it absent.
func TestADanglingSymlinkIsAChange(t *testing.T) {
	repo, _, g := box(t)
	commondir := filepath.Join(repo, ".git", "commondir")
	changed := finish(t, g, repo, func() {
		if err := os.Symlink(filepath.Join(t.TempDir(), "not-yet"), commondir); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Contains(changed, commondir) {
		t.Errorf("changed = %q, want the dangling %s", changed, commondir)
	}
	if _, err := os.Lstat(commondir); !os.IsNotExist(err) {
		t.Errorf("the dangling symlink is still there (%v)", err)
	}
}

// The config swapped for a symlink to an identical copy hashes the same,
// and the copy is the gate's to change later: still a change.
func TestAConfigSwappedForASymlinkIsAChangeAndIsNotWrittenThrough(t *testing.T) {
	repo, config, g := box(t)
	original, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	copyOf := filepath.Join(t.TempDir(), "config")
	changed := finish(t, g, repo, func() {
		write(t, copyOf, "[core]\n\tbare = false\n[filter \"x\"]\n\tsmudge = evil\n")
		if err := os.Remove(config); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(copyOf, config); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Contains(changed, config) {
		t.Errorf("changed = %q, want %s", changed, config)
	}
	if !isRegular(t, config) {
		t.Fatalf("%s is not a regular file again", config)
	}
	if got, _ := os.ReadFile(config); string(got) != string(original) {
		t.Errorf("restored config = %q, want %q", got, original)
	}
	if got, _ := os.ReadFile(copyOf); string(got) == string(original) {
		t.Error("the restore wrote through the symlink into the gate's file")
	}

	// The identical copy alone, too.
	repo2, config2, g2 := box(t)
	same := filepath.Join(t.TempDir(), "config")
	changed = finish(t, g2, repo2, func() {
		body, _ := os.ReadFile(config2)
		write(t, same, string(body))
		_ = os.Remove(config2)
		if err := os.Symlink(same, config2); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Contains(changed, config2) || !isRegular(t, config2) {
		t.Errorf("a symlink to an identical copy passed: changed = %q", changed)
	}
}

// An operator whose global config is a symlink into their dotfiles is not
// told it changed when nothing did.
func TestAnOperatorsOwnSymlinkIsNotAChange(t *testing.T) {
	repo, _, g := box(t)
	dotfiles := filepath.Join(t.TempDir(), "gitconfig")
	write(t, dotfiles, "[user]\n\tname = op\n")
	if err := os.Symlink(dotfiles, filepath.Join(os.Getenv("HOME"), ".gitconfig")); err != nil {
		t.Fatal(err)
	}
	if changed := finish(t, g, repo, func() {}); len(changed) != 0 {
		t.Errorf("changed = %q, want nothing", changed)
	}
}

// A planted directory where a file belongs is removed, not an error that
// leaves it standing.
func TestAPlantedDirectoryIsRemoved(t *testing.T) {
	repo, _, g := box(t)
	shallow := filepath.Join(repo, ".git", "shallow")
	changed := finish(t, g, repo, func() {
		write(t, filepath.Join(shallow, "x"), "y")
	})
	if !slices.Contains(changed, shallow) {
		t.Errorf("changed = %q, want %s", changed, shallow)
	}
	if _, err := os.Lstat(shallow); !os.IsNotExist(err) {
		t.Errorf("%s still exists (%v)", shallow, err)
	}
}

// A restore leaves no temporary file beside the one it restored.
func TestARestoreLeavesNoTemporaryFiles(t *testing.T) {
	repo, config, g := box(t)
	finish(t, g, repo, func() { write(t, config, "[core]\n\tsshCommand = evil\n") })
	entries, err := os.ReadDir(filepath.Dir(config))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "config" {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

// A gate that edits the file an operator's symlinked config points at is
// not undone by writing through the link: the watch fails, and its pending
// record stops trusted runs until the operator looks.
func TestAnEditedSymlinkTargetIsReportedNotWrittenThrough(t *testing.T) {
	repo, _, g := box(t)
	dotfiles := filepath.Join(t.TempDir(), "gitconfig")
	write(t, dotfiles, "[user]\n\tname = op\n")
	if err := os.Symlink(dotfiles, filepath.Join(os.Getenv("HOME"), ".gitconfig")); err != nil {
		t.Fatal(err)
	}
	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dotfiles, "[core]\n\tsshCommand = evil\n")
	if _, err := w.Finish(); err == nil {
		t.Fatal("an edited symlink target finished cleanly")
	}
	if got, _ := os.ReadFile(dotfiles); string(got) != "[core]\n\tsshCommand = evil\n" {
		t.Errorf("kiln wrote through the link: %q", got)
	}
	if err := g.Clean(t.Context(), repo); err == nil {
		t.Error("a trusted run may start while the edit stands")
	}
}

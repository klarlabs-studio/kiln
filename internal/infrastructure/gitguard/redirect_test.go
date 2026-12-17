package gitguard

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
)

// realBox is a real repository with two commits, HOME isolated, and the
// guard watching it.
func realBox(t *testing.T) (*gittest.Repo, *Guard) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	repo.Commit("second", "app.txt", "two\n")
	return repo, &Guard{StateDir: t.TempDir()}
}

// watchPlantFinish watches repo, lets plant change it, checks that git sees
// the change while it stands, and finishes the watch. It returns what the
// guard says changed.
func watchPlantFinish(t *testing.T, repo *gittest.Repo, g *Guard, plant func(), seen func() bool) []string {
	t.Helper()
	if seen() {
		t.Fatal("setup: the plant is visible before it was planted")
	}
	w, err := g.Watch(t.Context(), repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	plant()
	if !seen() {
		t.Fatal("setup: git does not see the plant")
	}
	changed, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if seen() {
		t.Errorf("git still sees the plant after the watch finished; changed = %q", changed)
	}
	return changed
}

func gitOut(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output() //nolint:gosec // test
	return strings.TrimSpace(string(out)), err
}

// #220 review B1: .git/commondir points git at another directory for the
// config, refs and objects. A gate that wrote it gave every later git in the
// clone its own remote URL, filters, credential helpers and sshCommand (a
// #141 bypass), and the guard did not look.
func TestAPlantedCommondirIsRestored(t *testing.T) {
	repo, g := realBox(t)
	repo.Git("remote", "add", "origin", "https://example.invalid/real.git")
	evilGit := filepath.Join(t.TempDir(), "evil.git")
	if out, err := exec.Command("cp", "-R", filepath.Join(repo.Dir, ".git"), evilGit).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if out, err := exec.Command("git", "--git-dir="+evilGit, "config", "remote.origin.url", //nolint:gosec // test
		"https://example.invalid/attacker.git").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	commondir := filepath.Join(repo.Dir, ".git", "commondir")
	changed := watchPlantFinish(t, repo, g,
		func() { write(t, commondir, evilGit+"\n") },
		func() bool {
			url, _ := gitOut(repo.Dir, "config", "remote.origin.url")
			return strings.Contains(url, "attacker")
		})
	if !slices.Contains(changed, commondir) {
		t.Errorf("changed = %q, want %s", changed, commondir)
	}
}

// objects/info/alternates lends the clone another directory's objects.
func TestPlantedAlternatesAreRestored(t *testing.T) {
	repo, g := realBox(t)
	other := gittest.New(t)
	foreign := other.Commit("not the box's", "x.txt", "x\n")
	alternates := filepath.Join(repo.Dir, ".git", "objects", "info", "alternates")
	changed := watchPlantFinish(t, repo, g,
		func() { write(t, alternates, filepath.Join(other.Dir, ".git", "objects")+"\n") },
		func() bool {
			_, err := gitOut(repo.Dir, "cat-file", "-e", foreign+"^{commit}")
			return err == nil
		})
	if !slices.Contains(changed, alternates) {
		t.Errorf("changed = %q, want %s", changed, alternates)
	}
}

// .git/shallow cuts a commit's history off: what is on the watched ref, and
// what a changelog or a diff base reads.
func TestAPlantedShallowIsRestored(t *testing.T) {
	repo, g := realBox(t)
	head := repo.Head()
	shallow := filepath.Join(repo.Dir, ".git", "shallow")
	changed := watchPlantFinish(t, repo, g,
		func() { write(t, shallow, head+"\n") },
		func() bool {
			n, _ := gitOut(repo.Dir, "rev-list", "--count", "HEAD")
			return n == "1"
		})
	if !slices.Contains(changed, shallow) {
		t.Errorf("changed = %q, want %s", changed, shallow)
	}
}

// The grafts #234 watches, through real git.
func TestPlantedGraftsAreRestoredForRealGit(t *testing.T) {
	repo, g := realBox(t)
	head := repo.Head()
	grafts := filepath.Join(repo.Dir, ".git", "info", "grafts")
	changed := watchPlantFinish(t, repo, g,
		func() { write(t, grafts, head+"\n") },
		func() bool {
			n, _ := gitOut(repo.Dir, "rev-list", "--count", "HEAD")
			return n == "1"
		})
	if !slices.Contains(changed, grafts) {
		t.Errorf("changed = %q, want %s", changed, grafts)
	}
}

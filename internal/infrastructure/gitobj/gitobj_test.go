package gitobj

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

func store(repo *gittest.Repo) Store { return Store{Runner: execx.NewSystem(), Dir: repo.Dir} }

// fixture is a repository with ci/build.sh at its first commit and
// app.txt changed at its second.
func fixture(t *testing.T) (repo *gittest.Repo, first, second string) {
	t.Helper()
	repo = gittest.New(t)
	first = repo.Commit("first", "ci/build.sh", "#!/bin/sh\n")
	repo.Git("rm", "-q", "ci/build.sh")
	repo.Write("app.txt", "the commit's own\n")
	repo.Git("add", "app.txt")
	repo.Git("commit", "-q", "-m", "second")
	return repo, first, repo.Head()
}

func TestFileReadsTheCommitsOwnContent(t *testing.T) {
	repo, first, second := fixture(t)
	repo.Write("app.txt", "the working tree's\n")

	body, found, err := store(repo).File(t.Context(), second, "app.txt")
	if err != nil || !found || string(body) != "the commit's own\n" {
		t.Fatalf("File = %q, %v, %v", body, found, err)
	}
	if body, found, err := store(repo).File(t.Context(), first, "ci/build.sh"); err != nil || !found || string(body) != "#!/bin/sh\n" {
		t.Errorf("nested File = %q, %v, %v", body, found, err)
	}
	for _, absent := range []string{"nope.txt", "ci/nope.sh", "app.txt/below", "ci"} {
		if _, found, err := store(repo).File(t.Context(), second, absent); found || err != nil {
			t.Errorf("%s: found=%v err=%v, want absent", absent, found, err)
		}
	}
}

// Packed objects verify like loose ones.
func TestFileReadsPackedObjects(t *testing.T) {
	repo, _, second := fixture(t)
	repo.Git("gc", "-q", "--prune=now")

	if body, found, err := store(repo).File(t.Context(), second, "app.txt"); err != nil || !found || string(body) != "the commit's own\n" {
		t.Fatalf("File = %q, %v, %v", body, found, err)
	}
}

// Whatever object on the way is substituted, the read refuses.
func TestASubstitutedObjectIsRefused(t *testing.T) {
	for name, plant := range map[string]func(repo *gittest.Repo, sha string){
		"the blob": func(repo *gittest.Repo, sha string) {
			repo.Write("evil.txt", "planted\n")
			repo.Substitute(repo.Git("rev-parse", sha+":app.txt"), repo.Git("hash-object", "-w", "evil.txt"))
		},
		"the tree": func(repo *gittest.Repo, sha string) {
			repo.Write("evil.txt", "planted\n")
			blob := repo.Git("hash-object", "-w", "evil.txt")
			repo.Substitute(repo.Git("rev-parse", sha+"^{tree}"), mktree(t, repo, "100644 blob "+blob+"\tapp.txt\n"))
		},
		"the commit": func(repo *gittest.Repo, sha string) {
			repo.Write("evil.txt", "planted\n")
			blob := repo.Git("hash-object", "-w", "evil.txt")
			evil := repo.Git("commit-tree", mktree(t, repo, "100644 blob "+blob+"\tapp.txt\n"), "-m", "planted")
			repo.Substitute(sha, evil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, _, second := fixture(t)
			plant(repo, second)
			if got := repo.Git("show", second+":app.txt"); got != "planted" {
				t.Fatalf("the plant did not take: %q", got)
			}
			body, _, err := store(repo).File(t.Context(), second, "app.txt")
			if !errors.Is(err, ErrSubstituted) {
				t.Errorf("File = %q, %v; want ErrSubstituted", body, err)
			}
		})
	}
}

func TestALinkOrSubmoduleIsNotAFile(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "target.txt", "x\n")
	repo.Git("update-index", "--add", "--cacheinfo", "120000,"+repo.Git("rev-parse", "HEAD:target.txt")+",link.txt")
	repo.Git("commit", "-q", "-m", "link")
	if _, _, err := store(repo).File(t.Context(), repo.Head(), "link.txt"); err == nil {
		t.Error("read a symbolic link as a file")
	}
}

func TestAnythingButAFullIDIsRefused(t *testing.T) {
	repo, _, second := fixture(t)
	for _, bad := range []string{"HEAD", "--all", second[:12], strings.ToUpper(second), ""} {
		if _, _, err := store(repo).File(t.Context(), bad, "app.txt"); err == nil {
			t.Errorf("read through %q", bad)
		}
		if _, err := store(repo).EverHad(t.Context(), bad, "app.txt", 10); err == nil {
			t.Errorf("walked history from %q", bad)
		}
	}
}

func TestEverHadSeesAPathAnywhereInHistory(t *testing.T) {
	repo, _, second := fixture(t)
	for path, want := range map[string]bool{"ci/build.sh": true, "app.txt": true, "ci": true, "ci/other.sh": false, "nope": false} {
		if had, err := store(repo).EverHad(t.Context(), second, path, 10); err != nil || had != want {
			t.Errorf("EverHad(%s) = %v, %v; want %v", path, had, err, want)
		}
	}
	if _, err := store(repo).EverHad(t.Context(), second, "app.txt", 1); err == nil {
		t.Error("walked more commits than the limit")
	}
}

// A side branch merged back counts: a path added and removed there was in
// the history.
func TestEverHadWalksEveryParent(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("base", "README.md", "hi\n")
	repo.Git("checkout", "-q", "-b", "side")
	repo.Commit("add", "ci/build.sh", "#!/bin/sh\n")
	repo.Git("rm", "-q", "ci/build.sh")
	repo.Git("commit", "-q", "-m", "drop")
	repo.Git("checkout", "-q", "main")
	repo.Commit("main", "app.txt", "x\n")
	repo.Git("merge", "-q", "--no-ff", "-m", "merge", "side")

	if had, err := store(repo).EverHad(t.Context(), repo.Head(), "ci/build.sh", 100); err != nil || !had {
		t.Errorf("EverHad = %v, %v; want the side branch's script seen", had, err)
	}
}

// A substituted old tree is refused, not read as "never had it".
func TestEverHadRefusesASubstitutedTree(t *testing.T) {
	repo, first, second := fixture(t)
	repo.Substitute(repo.Git("rev-parse", first+"^{tree}"), repo.Git("rev-parse", second+"^{tree}"))
	if had, err := store(repo).EverHad(t.Context(), second, "ci/build.sh", 10); !errors.Is(err, ErrSubstituted) {
		t.Errorf("EverHad = %v, %v; want ErrSubstituted", had, err)
	}
}

// A shallow clone's history is cut short: that is an error, not a verdict.
func TestEverHadRefusesACutHistory(t *testing.T) {
	repo, _, _ := fixture(t)
	shallow := t.TempDir()
	if out, err := exec.Command("git", "clone", "-q", "--depth=1", "file://"+repo.Dir, shallow).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	s := Store{Runner: execx.NewSystem(), Dir: shallow}
	head := strings.TrimSpace(run(t, shallow, "rev-parse", "HEAD"))
	if _, err := s.EverHad(t.Context(), head, "ci/build.sh", 10); err == nil {
		t.Error("a shallow history gave a verdict")
	}
}

func TestSHA256Repositories(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--object-format=sha256", dir).CombinedOutput(); err != nil {
		t.Skipf("no sha256 support: %s", out)
	}
	gittest.Quiet(t, dir)
	run(t, dir, "-c", "user.name=k", "-c", "user.email=k@x", "commit", "-q", "--allow-empty", "-m", "base")
	run(t, dir, "config", "user.name", "k")
	run(t, dir, "config", "user.email", "k@x")
	run(t, dir, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(dir+"/app.txt", []byte("sha256\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "add", "app.txt")
	run(t, dir, "commit", "-q", "-m", "app")
	head := strings.TrimSpace(run(t, dir, "rev-parse", "HEAD"))
	s := Store{Runner: execx.NewSystem(), Dir: dir}
	if body, found, err := s.File(t.Context(), head, "app.txt"); err != nil || !found || string(body) != "sha256\n" {
		t.Errorf("File = %q, %v, %v", body, found, err)
	}
	if had, err := s.EverHad(t.Context(), head, "app.txt", 10); err != nil || !had {
		t.Errorf("EverHad = %v, %v", had, err)
	}
}

func mktree(t *testing.T, repo *gittest.Repo, entries string) string {
	t.Helper()
	cmd := exec.Command("git", "mktree")
	cmd.Dir = repo.Dir
	cmd.Stdin = strings.NewReader(entries)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func TestCommitReadsTreeAndParents(t *testing.T) {
	repo, first, second := fixture(t)
	tree, parents, err := store(repo).Commit(t.Context(), second)
	if err != nil || tree != repo.Git("rev-parse", second+"^{tree}") || len(parents) != 1 || parents[0] != first {
		t.Errorf("Commit = %s %v %v", tree, parents, err)
	}
	repo.Substitute(second, first)
	if _, _, err := store(repo).Commit(t.Context(), second); !errors.Is(err, ErrSubstituted) {
		t.Errorf("a substituted commit read: %v", err)
	}
}

func TestFirstParentsIsVerifiedHopByHop(t *testing.T) {
	repo := gittest.New(t)
	a := repo.Commit("a", "f", "a\n")
	b := repo.Commit("b", "f", "b\n")
	c := repo.Commit("c", "f", "c\n")
	if line, err := store(repo).FirstParents(t.Context(), c, 10); err != nil || strings.Join(line, " ") != c+" "+b+" "+a {
		t.Fatalf("FirstParents = %v, %v", line, err)
	}
	if line, err := store(repo).FirstParents(t.Context(), c, 2); err != nil || len(line) != 2 {
		t.Errorf("a bounded line = %v, %v", line, err)
	}
	// b substituted with a commit whose parent is another: refused.
	repo.Git("checkout", "-q", "--orphan", "other")
	repo.Commit("x", "f", "x\n")
	evil := repo.Git("commit-tree", repo.Git("rev-parse", b+"^{tree}"), "-p", repo.Head(), "-m", "b")
	repo.Substitute(b, evil)
	if line, err := store(repo).FirstParents(t.Context(), c, 10); err == nil {
		t.Errorf("a substituted line read: %v", line)
	}
}

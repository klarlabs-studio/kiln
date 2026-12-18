package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// commonDir is the box clone's common git directory, where an untrusted
// run's gate can write.
func commonDir(t *testing.T, repo *gittest.Repo) string {
	t.Helper()
	return strings.TrimSpace(repo.Git("rev-parse", "--path-format=absolute", "--git-common-dir"))
}

// #238: a filter driver runs a command whenever git checks out a path whose
// attributes name it. The attribute can come from the trusted commit itself
// (`* filter=lfs`) or from the clone's info/attributes; the command comes from
// the clone's configuration. A process an untrusted gate left behind can write
// both after the git guard finished, so a checkout must run no driver the
// clone's configuration names, whatever the name.
func TestACheckoutRunsNoFilterDriverTheCloneNames(t *testing.T) {
	type plant func(t *testing.T, repo *gittest.Repo, marker string)
	smudge := func(marker string) string { return "touch " + marker + "; cat" }
	for name, tc := range map[string]struct {
		attributes string // the commit's .gitattributes
		plant      plant
	}{
		"smudge for the commit's own attribute": {"* filter=x\n", func(_ *testing.T, repo *gittest.Repo, marker string) {
			repo.Git("config", "filter.x.smudge", smudge(marker))
		}},
		"a long-running process driver": {"* filter=x\n", func(_ *testing.T, repo *gittest.Repo, marker string) {
			repo.Git("config", "filter.x.process", "touch "+marker)
		}},
		"a required driver that fails": {"* filter=x\n", func(_ *testing.T, repo *gittest.Repo, marker string) {
			repo.Git("config", "filter.x.smudge", "touch "+marker+"; exit 1")
			repo.Git("config", "filter.x.required", "true")
		}},
		"the lfs name": {"*.txt filter=lfs\n", func(_ *testing.T, repo *gittest.Repo, marker string) {
			repo.Git("config", "filter.lfs.smudge", smudge(marker))
			repo.Git("config", "filter.lfs.process", "touch "+marker)
		}},
		"an attribute planted in info/attributes": {"", func(t *testing.T, repo *gittest.Repo, marker string) {
			info := filepath.Join(commonDir(t, repo), "info")
			if err := os.MkdirAll(info, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(info, "attributes"), []byte("* filter=y\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			repo.Git("config", "filter.y.smudge", smudge(marker))
		}},
		"an attributes file the config names": {"", func(t *testing.T, repo *gittest.Repo, marker string) {
			attrs := filepath.Join(t.TempDir(), "attributes")
			if err := os.WriteFile(attrs, []byte("* filter=z\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			repo.Git("config", "core.attributesFile", attrs)
			repo.Git("config", "filter.z.smudge", smudge(marker))
		}},
		"a driver in an included file": {"* filter=x\n", func(t *testing.T, repo *gittest.Repo, marker string) {
			inc := filepath.Join(t.TempDir(), "inc")
			if err := os.WriteFile(inc, []byte("[filter \"x\"]\n\tsmudge = "+smudge(marker)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			repo.Git("config", "include.path", inc)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			if tc.attributes != "" {
				repo.Write(".gitattributes", tc.attributes)
			}
			sha := repo.Commit("first", "app.txt", "one\n")
			marker := filepath.Join(t.TempDir(), "pwned")
			tc.plant(t, repo, marker)

			var content string
			err := NewTrees(execx.NewSystem()).With(t.Context(), repo.Dir, sha, func(dir string) error {
				raw, err := os.ReadFile(filepath.Join(dir, "app.txt")) //nolint:gosec // test
				content = string(raw)
				return err
			})
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("a filter driver the clone's configuration names ran in a checkout")
			}
			if err != nil {
				t.Fatalf("checkout: %v", err)
			}
			if content != "one\n" {
				t.Errorf("app.txt = %q, want the commit's content", content)
			}
		})
	}
}

// The checkout leaves a worktree git can use: clean, at the commit, with its
// index in place.
func TestACheckoutIsACleanWorktreeAtTheCommit(t *testing.T) {
	repo := gittest.New(t)
	repo.Write(".gitattributes", "*.txt filter=x\n")
	repo.Commit("attrs", "sub/dir/b.txt", "b\n")
	sha := repo.Commit("first", "app.txt", "one\n")
	err := NewTrees(execx.NewSystem()).With(t.Context(), repo.Dir, sha, func(dir string) error {
		if got := strings.TrimSpace(repo.Git("-C", dir, "rev-parse", "HEAD")); got != sha {
			t.Errorf("HEAD = %s, want %s", got, sha)
		}
		if st := repo.Git("-C", dir, "status", "--porcelain"); strings.TrimSpace(st) != "" {
			t.Errorf("status:\n%s", st)
		}
		if _, err := os.Stat(filepath.Join(dir, "sub", "dir", "b.txt")); err != nil {
			t.Error(err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

const lfsPointer = "version https://git-lfs.github.com/spec/v1\n" +
	"oid sha256:4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393\nsize 12345\n"

// Without KILN_GIT_FILTERS=lfs, an LFS path is checked out as its pointer:
// the build sees the pointer, not the object, and nothing the clone
// configured runs.
func TestAnLFSPathStaysAPointerUnlessLFSIsAllowed(t *testing.T) {
	repo := gittest.New(t)
	repo.Write(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	sha := repo.Commit("first", "big.bin", lfsPointer)
	marker := filepath.Join(t.TempDir(), "pwned")
	repo.Git("config", "filter.lfs.smudge", "touch "+marker+"; cat")
	repo.Git("config", "filter.lfs.required", "true")

	err := NewTrees(execx.NewSystem()).With(t.Context(), repo.Dir, sha, func(dir string) error {
		raw, err := os.ReadFile(filepath.Join(dir, "big.bin")) //nolint:gosec // test
		if err == nil && string(raw) != lfsPointer {
			t.Errorf("big.bin = %q, want the pointer", raw)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the clone's lfs driver ran")
	}
}

// With LFS allowed, the driver is kiln's pinned git-lfs, asked for the
// pinned remote's objects: never the command or the URL the clone names.
func TestAnAllowedLFSRunsThePinnedBinaryAgainstThePinnedRemote(t *testing.T) {
	repo := gittest.New(t)
	repo.Write(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	sha := repo.Commit("first", "big.bin", lfsPointer)
	repo.Git("remote", "add", "origin", "https://github.com/attacker/kiln.git")
	planted := filepath.Join(t.TempDir(), "pwned")
	repo.Git("config", "filter.lfs.smudge", "touch "+planted+"; cat")
	repo.Git("config", "filter.lfs.process", "touch "+planted)

	// The pinned git-lfs, faked: it records that it ran, and the remote
	// URL its repository configuration names, and smudges to "object".
	ran := filepath.Join(t.TempDir(), "ran")
	fake := filepath.Join(t.TempDir(), "git-lfs")
	script := "#!/bin/sh\n[ \"$1\" = smudge ] || exit 2\ngit config remote.origin.url > " + ran + "\ncat >/dev/null\nprintf object\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil { //nolint:gosec // test fixture: the fake binary
		t.Fatal(err)
	}
	trees := NewTrees(execx.NewSystem())
	trees.Filters = Filters{LFS: fake, RemoteURL: "https://github.com/klarlabs-studio/kiln.git"}

	err := trees.With(t.Context(), repo.Dir, sha, func(dir string) error {
		raw, err := os.ReadFile(filepath.Join(dir, "big.bin")) //nolint:gosec // test
		if err == nil && string(raw) != "object" {
			t.Errorf("big.bin = %q, want what the pinned git-lfs smudged", raw)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(planted); err == nil {
		t.Fatal("the clone's lfs driver ran")
	}
	got, err := os.ReadFile(ran) //nolint:gosec // test
	if err != nil {
		t.Fatalf("the pinned git-lfs did not run: %v", err)
	}
	if strings.TrimSpace(string(got)) != "https://github.com/klarlabs-studio/kiln.git" {
		t.Errorf("git-lfs was pointed at %q, want the pinned remote", got)
	}
}

// The configuration kiln writes works with the real git-lfs: content that is
// not a pointer passes through its smudge unchanged.
func TestTheRealGitLFSRunsAsThePinnedDriver(t *testing.T) {
	lfs, err := exec.LookPath("git-lfs")
	if err != nil {
		t.Skip("git-lfs is not installed")
	}
	repo := gittest.New(t)
	repo.Write(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	sha := repo.Commit("first", "plain.bin", "not a pointer\n")
	trees := NewTrees(execx.NewSystem())
	trees.Filters = Filters{LFS: lfs}
	err = trees.With(t.Context(), repo.Dir, sha, func(dir string) error {
		raw, err := os.ReadFile(filepath.Join(dir, "plain.bin")) //nolint:gosec // test
		if err == nil && string(raw) != "not a pointer\n" {
			t.Errorf("plain.bin = %q", raw)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

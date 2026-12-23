package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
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
		"a driver in the user's global config": {"* filter=x\n", func(t *testing.T, _ *gittest.Repo, marker string) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			unsetGlobalConfig(t)
			if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[filter \"x\"]\n\tsmudge = "+smudge(marker)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"a driver and attributes in the XDG config": {"", func(t *testing.T, _ *gittest.Repo, marker string) {
			xdg := filepath.Join(t.TempDir(), "git")
			if err := os.MkdirAll(xdg, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_CONFIG_HOME", filepath.Dir(xdg))
			unsetGlobalConfig(t)
			if err := os.WriteFile(filepath.Join(xdg, "config"), []byte("[filter \"w\"]\n\tsmudge = "+smudge(marker)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// eol=crlf runs no code, but it changes the bytes a signed build
			// is made of.
			if err := os.WriteFile(filepath.Join(xdg, "attributes"), []byte("* filter=w eol=crlf\n"), 0o600); err != nil {
				t.Fatal(err)
			}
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
			err := NewTrees(execx.NewSystem()).With(t.Context(), repo.Dir, sha, func(tree ports.Checkout) error {
				raw, err := os.ReadFile(filepath.Join(tree.Dir, "app.txt")) //nolint:gosec // test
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
	err := NewTrees(execx.NewSystem()).With(t.Context(), repo.Dir, sha, func(tree ports.Checkout) error {
		dir := tree.Dir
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

	err := NewTrees(execx.NewSystem()).With(t.Context(), repo.Dir, sha, func(tree ports.Checkout) error {
		dir := tree.Dir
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
	real, err := exec.LookPath("git-lfs")
	if err != nil {
		t.Skip("git-lfs is not installed")
	}
	repo := gittest.New(t)
	repo.Write(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	sha := repo.Commit("first", "big.bin", "not a pointer\n")
	repo.Git("remote", "add", "origin", "https://github.com/attacker/kiln.git")
	planted := filepath.Join(t.TempDir(), "pwned")
	repo.Git("config", "filter.lfs.smudge", "touch "+planted+"; cat")
	repo.Git("config", "filter.lfs.process", "touch "+planted)

	// The pinned git-lfs: it records how it was started and the remote URL
	// its repository configuration names, then is the real one.
	ran := filepath.Join(t.TempDir(), "ran")
	pinned := filepath.Join(t.TempDir(), "git-lfs")
	script := "#!/bin/sh\necho \"$1 $(git config remote.origin.url)\" >> " + ran + "\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(pinned, []byte(script), 0o700); err != nil { //nolint:gosec // test fixture: the pinned binary
		t.Fatal(err)
	}
	trees := NewTrees(execx.NewSystem())
	trees.Filters = Filters{LFS: pinned, RemoteURL: "https://github.com/klarlabs-studio/kiln.git"}

	err = trees.With(t.Context(), repo.Dir, sha, func(tree ports.Checkout) error {
		dir := tree.Dir
		raw, err := os.ReadFile(filepath.Join(dir, "big.bin")) //nolint:gosec // test
		if err == nil && string(raw) != "not a pointer\n" {
			t.Errorf("big.bin = %q", raw)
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
	if strings.TrimSpace(string(got)) != "filter-process https://github.com/klarlabs-studio/kiln.git" {
		t.Errorf("git-lfs ran as %q, want one filter-process against the pinned remote", got)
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
	err = trees.With(t.Context(), repo.Dir, sha, func(tree ports.Checkout) error {
		dir := tree.Dir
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

// unsetGlobalConfig lets git find the user's global configuration where it
// normally would, in HOME and XDG_CONFIG_HOME, for the rest of the test.
func unsetGlobalConfig(t *testing.T) {
	t.Helper()
	for _, name := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM"} {
		if old, ok := os.LookupEnv(name); ok {
			t.Cleanup(func() { _ = os.Setenv(name, old) })
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Review of #244, blocker 1: a repository whose path holds a space.
func TestACheckoutOfARepositoryWhosePathHasASpace(t *testing.T) {
	src := gittest.New(t)
	sha := src.Commit("first", "app.txt", "one\n")
	dir := filepath.Join(t.TempDir(), "with space", "repo")
	if out, err := exec.Command("git", "clone", "-q", src.Dir, dir).CombinedOutput(); err != nil { //nolint:gosec // test
		t.Fatalf("%v: %s", err, out)
	}
	err := NewTrees(execx.NewSystem()).With(t.Context(), dir, sha, func(co ports.Checkout) error {
		tree := co.Dir
		raw, err := os.ReadFile(filepath.Join(tree, "app.txt")) //nolint:gosec // test
		if err == nil && string(raw) != "one\n" {
			t.Errorf("app.txt = %q", raw)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

type warnings struct{ said []string }

func (w *warnings) Warn(msg string, _ ...any) { w.said = append(w.said, msg) }

// An LFS repository checked out without KILN_GIT_FILTERS=lfs builds from
// pointer files: said, every time, rather than signed in silence.
func TestAnLFSRepositoryCheckedOutAsPointersIsSaid(t *testing.T) {
	repo := gittest.New(t)
	repo.Write("assets/.gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	sha := repo.Commit("first", "assets/big.bin", lfsPointer)
	plain := gittest.New(t)
	plainSHA := plain.Commit("first", "app.txt", "one\n")

	said := &warnings{}
	trees := NewTrees(execx.NewSystem())
	trees.Filters = Filters{Log: said}
	for _, c := range []struct {
		dir, sha string
		want     int
	}{{repo.Dir, sha, 1}, {plain.Dir, plainSHA, 0}} {
		said.said = nil
		if err := trees.With(t.Context(), c.dir, c.sha, func(ports.Checkout) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if len(said.said) != c.want {
			t.Errorf("%s: warned %q, want %d warning(s)", c.dir, said.said, c.want)
		}
	}
	trees.Filters.LFS = "/nonexistent/git-lfs"
	said.said = nil
	_ = trees.With(t.Context(), plain.Dir, plainSHA, func(ports.Checkout) error { return nil })
	if len(said.said) != 0 {
		t.Errorf("warned with LFS allowed: %q", said.said)
	}
}

// The configuration kiln writes runs git-lfs as a long-running process (one
// process for the checkout, not one per object), names the pinned remote,
// and reads no attributes file of the user's.
func TestTheCheckoutConfigurationIsKilns(t *testing.T) {
	got := map[string]string{}
	for _, kv := range (Filters{LFS: "/opt/git lfs/git-lfs", RemoteURL: "https://github.com/o/r.git"}).config() {
		got[kv[0]] = kv[1]
	}
	if got["filter.lfs.process"] != "'/opt/git lfs/git-lfs' filter-process" || got["filter.lfs.required"] != "true" ||
		got["remote.origin.url"] != "https://github.com/o/r.git" || got["core.attributesFile"] != os.DevNull {
		t.Errorf("config: %v", got)
	}
	if none := (Filters{}).config(); len(none) != 1 || none[0] != [2]string{"core.attributesFile", os.DevNull} {
		t.Errorf("without LFS: %v", none)
	}
}

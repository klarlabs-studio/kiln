package worktree

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// #228: a build step can write into the box clone's .git. A replace ref
// (`git replace <object> <other>`, or any ref under GIT_REPLACE_REF_BASE)
// makes git answer every lookup of the object with another, and
// .git/info/grafts gives a commit other parents. A trusted run's worktree,
// the digest it publishes and the tree its proof is keyed by must be the
// commit's own regardless.

// plain runs git as a bare `git` would, without kiln's hardening: what an
// attacker's plant does to an ordinary lookup. It proves each plant works,
// so a passing test is not a plant that never took.
func plain(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // test helper
	cmd.Dir = dir
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr // git hints that grafts are deprecated, on stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// hardened runs git through kiln's own runner.
func hardened(t *testing.T, dir string, args ...string) string {
	t.Helper()
	res, err := execx.NewSystem().Run(t.Context(), execx.Cmd{Name: "git", Args: args, Dir: dir})
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return res.Stdout
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// trustedBuild is what a trusted run of sha would check out, publish and
// key its proof by: the worktree's file, the digest of the commit's archive
// and the commit's tree id, all read the way kiln reads them.
type trustedBuild struct {
	file, archive, tree string
}

func build(t *testing.T, repo, sha string) trustedBuild {
	t.Helper()
	tree, err := Add(t.Context(), execx.NewSystem(), repo, sha)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Close(t.Context()) }()
	file, err := os.ReadFile(filepath.Join(tree.Path, "app.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return trustedBuild{
		file:    string(file),
		archive: digest(hardened(t, repo, "archive", "--format=tar", sha)),
		tree:    strings.TrimSpace(hardened(t, repo, "rev-parse", sha+"^{tree}")),
	}
}

func TestAReplaceRefDoesNotChangeWhatATrustedRunBuilds(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, dir, sha string){
		"the file's blob": func(t *testing.T, dir, sha string) {
			evil := plain(t, dir, "planted\n", "hash-object", "-w", "--stdin")
			plain(t, dir, "", "replace", plain(t, dir, "", "rev-parse", sha+":app.txt"), evil)
		},
		"the commit's tree": func(t *testing.T, dir, sha string) {
			evil := plain(t, dir, "planted\n", "hash-object", "-w", "--stdin")
			tree := plain(t, dir, "100644 blob "+evil+"\tapp.txt\n", "mktree")
			plain(t, dir, "", "replace", plain(t, dir, "", "rev-parse", sha+"^{tree}"), tree)
		},
		"the commit": func(t *testing.T, dir, sha string) {
			evil := plain(t, dir, "planted\n", "hash-object", "-w", "--stdin")
			tree := plain(t, dir, "100644 blob "+evil+"\tapp.txt\n", "mktree")
			commit := plain(t, dir, "", "commit-tree", tree, "-p", sha+"^", "-m", "planted")
			plain(t, dir, "", "replace", sha, commit)
		},
		"a ref under GIT_REPLACE_REF_BASE": func(t *testing.T, dir, sha string) {
			evil := plain(t, dir, "planted\n", "hash-object", "-w", "--stdin")
			plain(t, dir, "", "update-ref", "refs/planted/"+plain(t, dir, "", "rev-parse", sha+":app.txt"), evil)
			t.Setenv("GIT_REPLACE_REF_BASE", "refs/planted/")
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			repo.Commit("first", "app.txt", "first\n")
			sha := repo.Commit("second", "app.txt", "the commit's own\n")
			want := build(t, repo.Dir, sha)

			plant(t, repo.Dir, sha)
			if got := plain(t, repo.Dir, "", "show", sha+":app.txt"); got != "planted" {
				t.Fatalf("the plant did not take: a plain git reads %q", got)
			}

			if got := build(t, repo.Dir, sha); got != want {
				t.Errorf("trusted build with the plant = %+v, want the commit's own %+v", got, want)
			}
		})
	}
}

// Grafts give a commit other parents. core.useReplaceRefs and
// GIT_NO_REPLACE_OBJECTS leave them on; only GIT_GRAFT_FILE turns them off.
// A build's history (a changelog, a base tree to diff against, the
// previous tag) must be the commit's own.
func TestGraftsDoNotChangeATrustedRunsHistory(t *testing.T) {
	repo := gittest.New(t)
	parent := repo.Commit("first", "app.txt", "first\n")
	sha := repo.Commit("second", "app.txt", "second\n")
	orphan := plain(t, repo.Dir, "", "commit-tree", plain(t, repo.Dir, "", "rev-parse", sha+"^{tree}"), "-m", "planted")
	if err := os.WriteFile(filepath.Join(repo.Dir, ".git", "info", "grafts"), []byte(sha+" "+orphan+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := plain(t, repo.Dir, "", "rev-parse", sha+"^"); got != orphan {
		t.Fatalf("the graft did not take: a plain git sees parent %s", got)
	}

	tree, err := Add(t.Context(), execx.NewSystem(), repo.Dir, sha)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Close(t.Context()) }()
	if got := strings.TrimSpace(hardened(t, tree.Path, "rev-parse", "HEAD^")); got != parent {
		t.Errorf("in the trusted worktree HEAD^ = %s, want the commit's own parent %s", got, parent)
	}
	if got := strings.Fields(hardened(t, tree.Path, "log", "--format=%H")); len(got) != 2 || got[1] != parent {
		t.Errorf("history in the trusted worktree = %v, want [%s %s]", got, sha, parent)
	}
}

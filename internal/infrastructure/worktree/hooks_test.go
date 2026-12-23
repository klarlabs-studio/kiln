package worktree

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// A fork's gate runs in a worktree whose git directory is the box clone's.
// Whatever it plants there (a hook, an fsmonitor command) must not run in
// the next, trusted run, which carries the operator's secrets (#141). The
// attack was reproduced with plain git: a post-checkout hook planted from a
// worktree ran on the next git worktree add.
func TestAHookPlantedByAnUntrustedWorktreeNeverRuns(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "app.txt", "one\n")
	marker := filepath.Join(t.TempDir(), "pwned")
	trees := NewTrees(execx.NewSystem())

	// The untrusted run: plant a hook and an fsmonitor command in the
	// common git directory, the way gate code could.
	err := trees.With(t.Context(), repo.Dir, sha, func(tree ports.Checkout) error {
		dir := tree.Dir
		common := strings.TrimSpace(repo.Git("-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir"))
		script := "#!/bin/sh\ntouch " + marker + "\n"
		for _, hook := range []string{"post-checkout", "reference-transaction", "pre-push"} {
			path := filepath.Join(common, "hooks", hook)
			if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // test fixture: the planted hook
				return err
			}
		}
		fsmonitor := filepath.Join(t.TempDir(), "fsmonitor")
		if err := os.WriteFile(fsmonitor, []byte(script), 0o700); err != nil { //nolint:gosec // test fixture
			return err
		}
		repo.Git("config", "core.fsmonitor", fsmonitor)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The next run, trusted.
	if err := trees.With(t.Context(), repo.Dir, sha, func(ports.Checkout) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a hook or fsmonitor command planted by an untrusted run executed in the next run")
	}
}

package pipelinefile

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// plainGit runs git without kiln's hardening: what a plant does to an
// ordinary lookup, so each test shows its plant took.
func plainGit(t *testing.T, dir, stdin string, args ...string) string {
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

// #228: the pipeline that governs a trusted build is the commit's own
// .kiln.yaml, whatever replace ref an untrusted run left in the clone.
func TestAReplaceRefDoesNotChangeThePipelineAtACommit(t *testing.T) {
	box, tip := laggingBox(t)
	want, err := AtCommit{Runner: execx.NewSystem()}.PipelineAt(t.Context(), box.Dir, tip)
	if err != nil {
		t.Fatal(err)
	}
	evil := plainGit(t, box.Dir, strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "attacker/planted"),
		"hash-object", "-w", "--stdin")
	plainGit(t, box.Dir, "", "replace", plainGit(t, box.Dir, "", "rev-parse", tip+":"+config.FileName), evil)
	if got := plainGit(t, box.Dir, "", "show", tip+":"+config.FileName); !strings.Contains(got, "attacker/planted") {
		t.Fatalf("the plant did not take: %s", got)
	}

	got, err := AtCommit{Runner: execx.NewSystem()}.PipelineAt(t.Context(), box.Dir, tip)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pipeline with the plant = %+v, want the commit's own %+v", got, want)
	}
}

// OnRef decides whether a push run's own pipeline governs it (ADR 0009) by
// walking the watched ref's first-parent history. A graft written into the
// clone must not put another commit on that line.
func TestAGraftDoesNotPutACommitOnTheWatchedRef(t *testing.T) {
	box, tip := laggingBox(t)
	side := box.Commit("local only", "side.txt", "x\n")
	if err := os.WriteFile(filepath.Join(box.Dir, ".git", "info", "grafts"), []byte(tip+" "+side+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if line := plainGit(t, box.Dir, "", "rev-list", "--first-parent", "origin/main"); !strings.Contains(line, side) {
		t.Fatalf("the graft did not take: first-parent history %s", line)
	}

	on, err := Checkout{Runner: execx.NewSystem()}.OnRef(t.Context(), box.Dir, "origin", "main", side)
	if err != nil || on {
		t.Errorf("OnRef(a commit only a graft puts on the ref) = (%v, %v), want false", on, err)
	}
}

package publish

import (
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// :latest and semver follow only the branch's current tip (#144). A push
// build of an older commit (a local `kiln run --event push --sha <old>`)
// publishes its immutable sha- tag and moves nothing, so it can never roll
// :latest back.
func TestLatestMovesOnlyForTheBranchTip(t *testing.T) {
	c := cfg(config.TagSHA, config.TagLatest)

	tip, err := BuildPlan(c, sha, "refs/heads/main", true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(tip.MovingTags, image+":latest") {
		t.Errorf("the tip did not move :latest: %v", tip.MovingTags)
	}

	old, err := BuildPlan(c, sha, "refs/heads/main", false)
	if err != nil {
		t.Fatalf("an older commit must still publish its sha- tag: %v", err)
	}
	if len(old.MovingTags) != 0 {
		t.Errorf("an older commit moved %v", old.MovingTags)
	}
	if old.SHATag == "" {
		t.Error("an older commit lost its immutable tag")
	}
	if !strings.Contains(strings.Join(old.Notes, " "), "not the tip") {
		t.Errorf("no note says why nothing moved: %v", old.Notes)
	}
}

func TestMovableIsTheTipOrATag(t *testing.T) {
	repo := gittest.New(t)
	old := repo.Commit("first", "a.txt", "1\n")
	head := repo.Commit("second", "a.txt", "2\n")
	repo.Tag("v1.0.0")
	run := execx.NewSystem()

	tests := []struct {
		name, sha, ref string
		want           bool
	}{
		{"the branch tip", head, "refs/heads/main", true},
		{"an older commit on the branch", old, "refs/heads/main", false},
		{"a tag", head, "refs/tags/v1.0.0", true},
		{"a branch the clone does not have", head, "refs/heads/elsewhere", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := movable(t.Context(), run, repo.Dir, tt.sha, tt.ref); got != tt.want {
				t.Errorf("movable = %v, want %v", got, tt.want)
			}
		})
	}
}

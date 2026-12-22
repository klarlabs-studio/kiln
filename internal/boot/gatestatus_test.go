package boot

import (
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// #343: the forge's statuses only when there is a forge to ask: a nil
// client is no reader, never a typed nil the engine would call. Without
// one, a repository that turns warden's status on records it as unknown.
func TestCommitStatusesAreTheForgeWhenThereIsOne(t *testing.T) {
	if got := commitStatuses(nil); got != nil {
		t.Errorf("no client: %#v, want nil", got)
	}
	if got := commitStatuses(github.NewClient("tok", github.Repo{Owner: "o", Name: "r"}, obs.Discard())); got == nil {
		t.Error("a client with a token: nil, want the forge")
	}
	if got := commitStatuses(github.NewClient("", github.Repo{Owner: "o", Name: "r"}, obs.Discard())); got != nil {
		t.Errorf("a client with no credential: %#v, want nil", got)
	}
}

// Every box's engine looks for warden's status after a passing gate, and
// a box on GitHub with a token reads it from the forge. The client is
// never printed: it holds the token.
func TestTheEngineCountsTheGatesStatus(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	e := env(t)
	e.RemoteURL = "https://github.com/o/r.git"
	e.Token = "tok"
	deps := build(t, repo.Dir, e)
	if deps.Engine.StatusConfig == nil {
		t.Error("the engine does not look for warden's status")
	}
	if deps.Engine.Statuses == nil {
		t.Error("a token on GitHub: the engine cannot read statuses, want the forge")
	}
}

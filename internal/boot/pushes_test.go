package boot

import (
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// The tree key asks the forge what a push measured from (#279) only when
// there is a forge to ask: a nil client is no PushHistory, never a typed nil
// the engine would call.
func TestThePushHistoryIsTheForgeWhenThereIsOne(t *testing.T) {
	if got := pushHistory(nil); got != nil {
		t.Errorf("no client: %#v, want nil", got)
	}
	gh := github.NewClient("tok", github.Repo{Owner: "o", Name: "r"}, obs.Discard())
	if got := pushHistory(gh); got == nil {
		t.Error("a client with a token: nil, want the forge")
	}
	if got := pushHistory(github.NewClient("", github.Repo{Owner: "o", Name: "r"}, obs.Discard())); got != nil {
		t.Errorf("a client with no credential: %#v, want nil", got)
	}
}

// A box on GitHub with a token gives its engine the forge's push history
// (#279). (A box without one is pushHistory's nil, above: Build would read
// the operator's stored token here, so that case is not asked of it.) The
// client is never printed: it holds the token.
func TestTheEngineAsksTheForgeWhatAPushMeasuredFrom(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	e := env(t)
	e.RemoteURL = "https://github.com/o/r.git"
	e.Token = "tok"
	if deps := build(t, repo.Dir, e); deps.Engine.Pushes == nil {
		t.Error("a token on GitHub: the engine has no push history, want the forge")
	}
}

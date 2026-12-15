package boot

import (
	"os"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// A box's git pushes the note with the token kiln holds (#193): a command
// that fetches and gates exports it up front, and the engine renews it
// before each gate.
func TestBuildExportsTheGitTokenForACommandThatPushes(t *testing.T) {
	t.Setenv(gitcred.TokenEnv, "")
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.Token = "tok-193"

	deps, err := Build(t.Context(), Options{Dir: repo.Dir, Env: &e, Log: obs.Discard(), GitCredential: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv(gitcred.TokenEnv); got != "tok-193" {
		t.Errorf("%s = %q", gitcred.TokenEnv, got)
	}
	if deps.Engine.GitCredential == nil {
		t.Error("the engine cannot renew the credential before a gate")
	}
}

// Status, prune and the rest touch no remote: they leave the variable alone,
// and only the engine's gate renews it.
func TestBuildLeavesTheGitTokenToTheGateOtherwise(t *testing.T) {
	t.Setenv(gitcred.TokenEnv, "")
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.Token = "tok-193"

	deps := build(t, repo.Dir, e)
	if got := os.Getenv(gitcred.TokenEnv); got != "" {
		t.Errorf("%s = %q before any gate", gitcred.TokenEnv, got)
	}
	if err := deps.Engine.GitCredential(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv(gitcred.TokenEnv); got != "tok-193" {
		t.Errorf("%s = %q after the renewal", gitcred.TokenEnv, got)
	}
}

package boot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
)

// fillWith asks deps' git runner for the github.com credential.
func fillWith(t *testing.T, deps *Deps) string {
	t.Helper()
	res, _ := deps.GitRunner.Run(t.Context(), execx.Cmd{
		Name: "git", Args: []string{"credential", "fill"}, Dir: deps.Dir,
		Env:   append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS="),
		Stdin: strings.NewReader("protocol=https\nhost=github.com\n\n"),
	})
	return res.Stdout
}

// Review of #198: a trusted gate runs repository and dependency code. Its
// steps must not hold kiln's token, which can post statuses and push; only
// kiln's own git does.
func TestTheGateNeverSeesKilnsToken(t *testing.T) {
	if _, set := os.LookupEnv(gitcred.TokenEnv); set {
		t.Skipf("%s is set in the test's own environment", gitcred.TokenEnv)
	}
	repo := gittest.New(t)
	sha := repo.Commit("first", "app.txt", "one\n")
	dump := filepath.Join(t.TempDir(), "gate.env")
	stub := filepath.Join(t.TempDir(), "warden-stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nenv > "+dump+"\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	e := env(t)
	e.Warden = stub
	e.Token = "tok-gate-198"

	deps := build(t, repo.Dir, e)
	if err := deps.Engine.Prover.Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: isolation.For(isolation.EventPush, false),
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}
	gateEnv, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gateEnv), "tok-gate-198") || strings.Contains(string(gateEnv), gitcred.TokenEnv+"=") {
		t.Error("a trusted gate step's environment holds kiln's token")
	}
	if v := os.Getenv(gitcred.TokenEnv); v != "" {
		t.Errorf("%s is in kiln's process environment", gitcred.TokenEnv)
	}
	if out := fillWith(t, deps); !strings.Contains(out, "password=tok-gate-198\n") {
		t.Error("kiln's own git did not get the token")
	}
}

// Fleet mode builds one box after another in one process: each box's git
// answers with its own token.
func TestEachBoxsGitUsesItsOwnToken(t *testing.T) {
	a, b := gittest.New(t), gittest.New(t)
	ea, eb := env(t), env(t)
	ea.Token, eb.Token = "tok-box-a", "tok-box-b"

	depsA := build(t, a.Dir, ea)
	depsB := build(t, b.Dir, eb)
	if out := fillWith(t, depsB); !strings.Contains(out, "password=tok-box-b\n") || strings.Contains(out, "tok-box-a") {
		t.Error("box B's git did not answer with box B's token")
	}
	if out := fillWith(t, depsA); !strings.Contains(out, "password=tok-box-a\n") {
		t.Error("box A's git did not answer with box A's token")
	}
}

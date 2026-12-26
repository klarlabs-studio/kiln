package prove

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

var (
	trusted   = isolation.For(isolation.EventPush, false)
	untrusted = isolation.For(isolation.EventPullRequest, true)
)

// fakeRepo scripts the git calls a worktree needs so a prove test does not
// have to touch the disk. Tests that care about the checkout itself use a real
// repository instead.
// fakeRepo is a runner on which every git command succeeds silently, but
// for the question the checkout asks of its new worktree (#238).
//
// pack-objects writes the pack file the checkout's verified store is built
// from (#241), as the real one does.
func fakeRepo() *execx.Fake {
	return execx.NewFake().On("git rev-parse --path-format=absolute --git-common-dir", execx.Response{
		Stdout: "/repo/.git\n/repo/.git/worktrees/tree\n/repo/.git/worktrees/tree/index\nsha1\n",
	}).On("git --git-dir=", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		// Where HEAD is after a setup (headIsTheCommit): the commit.
		if slices.Contains(c.Args, "rev-parse") && slices.Contains(c.Args, "HEAD") {
			return execx.Result{Stdout: "abc123\n"}, nil
		}
		return execx.Result{}, nil
	}}).On("git --git-dir=/repo/.git pack-objects", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.Result{}, os.WriteFile(c.Args[len(c.Args)-1]+"-0.pack", nil, 0o600)
	}})
}

func TestProveRunsTheGateInAWorktree(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")

	var ranIn string
	fake := execx.NewFake()
	fake.On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		ranIn = c.Dir
		return execx.Result{}, nil
	}})
	// git must be real so the worktree actually exists; everything else is
	// scripted. The Fake handles both because it matches on the command line.
	fake.On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})

	if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: trusted,
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}

	if ranIn == "" || ranIn == repo.Dir {
		t.Errorf("gate ran in %q, want a disposable worktree, not the operator's checkout", ranIn)
	}
	if _, err := os.Stat(ranIn); !os.IsNotExist(err) {
		t.Error("the worktree survived the run")
	}
}

func TestGateFailureIsDistinguishable(t *testing.T) {
	fake := fakeRepo().On("warden run pre-push", execx.Response{ExitCode: 1, Stderr: "lint failed"})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})

	// "your change did not pass" must not read the same as "kiln broke".
	if !errors.Is(err, ports.ErrGateFailed) {
		t.Fatalf("err = %v, want ports.ErrGateFailed", err)
	}
	// What warden printed is in the box log, not in the reason: its stderr
	// can hold only a warning while a step failed (#362).
	if strings.Contains(err.Error(), "lint failed") || !strings.Contains(err.Error(), "box log") {
		t.Errorf("error should point to the box log, not quote warden's stderr: %v", err)
	}
}

func TestMissingWardenIsAFailureNotASkip(t *testing.T) {
	fake := fakeRepo().Absent("warden")

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})

	if !errors.Is(err, ports.ErrToolMissing) {
		t.Fatalf("err = %v, want ports.ErrToolMissing", err)
	}
	// The check must happen before the checkout, so the operator learns
	// immediately rather than after a clone.
	if fake.Ran("git worktree add") {
		t.Errorf("checked out a tree before noticing the missing gate: %s", fake.Transcript())
	}
}

func TestNoxEnabledButMissingIsAFailure(t *testing.T) {
	fake := fakeRepo().Absent("nox")

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Nox: true,
	})

	if !errors.Is(err, ports.ErrToolMissing) {
		t.Fatalf("err = %v, want ports.ErrToolMissing", err)
	}
	if !strings.Contains(err.Error(), "prove.nox") {
		t.Errorf("error should name the setting that turns it off, got %v", err)
	}
}

func TestNoxDisabledDoesNotRequireNox(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")

	fake := execx.NewFake().Absent("nox")
	fake.On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})

	if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: trusted, Nox: false,
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}
	if fake.Ran("nox") {
		t.Errorf("ran the scanner with prove.nox off: %s", fake.Transcript())
	}
}

func TestNoxRunsAfterTheGate(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")

	fake := execx.NewFake()
	fake.On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})

	if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: trusted, Nox: true,
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}

	lines := fake.Lines()
	gate := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "warden run") })
	scan := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "nox scan") })
	if gate < 0 || scan < 0 || gate > scan {
		t.Errorf("gate must run before the scan: %s", fake.Transcript())
	}
}

func TestNoxFindingsFailTheProve(t *testing.T) {
	fake := fakeRepo().On("nox scan", execx.Response{ExitCode: 1, Stderr: "1 critical finding"})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Nox: true,
	})

	if !errors.Is(err, ports.ErrGateFailed) {
		t.Fatalf("err = %v, want ports.ErrGateFailed", err)
	}
}

// A trusted gate inherits the operator's environment, every variable of it,
// with only its caches replaced by the run's own (#339).
func TestTrustedRunInheritsTheEnvironment(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_trusted")
	t.Setenv("KILN_TEST_INHERITED", "kept")
	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})

	cmd := fake.Find("warden run pre-push")
	if cmd == nil {
		t.Fatalf("gate not run: %s", fake.Transcript())
	}
	// Warden needs its signing key, and a repository's own checks may
	// legitimately need credentials.
	caches := map[string]bool{"GOMODCACHE": true, "GOCACHE": true, "CARGO_HOME": true, "GOENV": true,
		"npm_config_cache": true, "npm_config_userconfig": true, "npm_config_globalconfig": true}
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if caches[name] {
			continue
		}
		if got := envValue(cmd.Env, name); got != value {
			t.Errorf("%s = %q, want the inherited %q", name, got, value)
		}
	}
}

func TestForkRunGetsAScrubbedEnvironment(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_secret")
	t.Setenv("REGISTRY_PASSWORD", "hunter2")
	t.Setenv("KILN_TRUSTED_KEYS", "AAAA")
	t.Setenv("HOME", "/home/build")

	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: untrusted,
	})

	cmd := fake.Find("warden run pre-push")
	if cmd == nil {
		t.Fatalf("gate not run: %s", fake.Transcript())
	}
	if cmd.Env == nil {
		t.Fatal("a fork run must get an explicit, scrubbed environment")
	}
	for _, kv := range cmd.Env {
		name, _, _ := strings.Cut(kv, "=")
		if execx.IsSecretVar(name) {
			t.Errorf("fork run can see a credential: %s", name)
		}
	}
	if !slices.Contains(cmd.Env, "HOME=/home/build") {
		t.Error("scrubbing removed an ordinary variable the build needs")
	}
	if !slices.Contains(cmd.Env, "KILN_ISOLATED=1") {
		t.Error("an isolated run should be able to tell that it is isolated")
	}
}

func TestForkScanAlsoRunsScrubbed(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_secret")

	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: untrusted, Nox: true,
	})

	cmd := fake.Find("nox scan")
	if cmd == nil {
		t.Fatalf("scan not run: %s", fake.Transcript())
	}
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "GITHUB_TOKEN=") {
			t.Error("the scanner ran with a credential on a fork PR")
		}
	}
}

func TestProveRejectsAnEmptySHA(t *testing.T) {
	if err := NewWarden(fakeRepo(), "warden", "nox").Prove(t.Context(), ports.ProveRequest{RepoDir: "/repo"}); err == nil {
		t.Error("Prove accepted an empty commit")
	}
}

func TestCustomBinariesAreHonoured(t *testing.T) {
	fake := fakeRepo()
	_ = NewWarden(fake, "warden-next", "nox-next").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Nox: true,
	})

	if !fake.Ran("warden-next run pre-push") || !fake.Ran("nox-next scan") {
		t.Errorf("KILN_WARDEN/KILN_NOX not honoured: %s", fake.Transcript())
	}
}

func TestEmptyBinaryNamesDefault(t *testing.T) {
	w := NewWarden(fakeRepo(), "", "")
	if w.WardenBin != "warden" || w.NoxBin != "nox" {
		t.Errorf("defaults = %q/%q", w.WardenBin, w.NoxBin)
	}
}

func TestFuncAdapter(t *testing.T) {
	called := false
	var p ports.Prover = ports.ProveFunc(func(_ context.Context, _ ports.ProveRequest) error {
		called = true
		return nil
	})

	if err := p.Prove(t.Context(), ports.ProveRequest{}); err != nil || !called {
		t.Errorf("ports.ProveFunc adapter did not delegate (err=%v)", err)
	}
}

// The gate must never be invoked in its pushing form. `warden run pre-push`
// without --attest-only fast-forwards and pushes the branch; from a build box
// that is a write nobody asked for, and in a detached worktree it aborts with
// "branch changed mid-run". Warden's CI mode is the only correct invocation.
func TestGateIsInvokedInAttestOnlyMode(t *testing.T) {
	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})

	cmd := fake.Find("warden run pre-push")
	if cmd == nil {
		t.Fatalf("gate not run: %s", fake.Transcript())
	}
	if !slices.Contains(cmd.Args, "--attest-only") {
		t.Errorf("kiln invoked the pushing form of the gate: %s", cmd.String())
	}
}

func TestGateRunsWithNoStdin(t *testing.T) {
	// warden's pre-push path reads a push payload from stdin and decides
	// whether there is anything to gate. Kiln gives it none; warden treats
	// "no refs at all" as gatable, so this must stay a real run rather than a
	// silent pass. Asserting kiln sends nothing keeps that contract visible.
	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})

	if cmd := fake.Find("warden run pre-push"); cmd.Stdin != nil {
		t.Error("kiln fed the gate a push payload it did not construct")
	}
}

// Warden's exit codes are a sysexits(3) contract, not a boolean. Collapsing
// them cost a real box a red "gate failed" on a healthy main: the gate had not
// rejected anything, it had never run.
func TestAnEnvironmentFailureIsNotAGateFailure(t *testing.T) {
	fake := fakeRepo().On("warden run pre-push", execx.Response{
		ExitCode: 78,
		Stderr:   "step test could not run: its toolchain or dependencies are not installed",
	})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})

	if errors.Is(err, ports.ErrGateFailed) {
		// This is the bug: it tells the author their change is bad when
		// nothing looked at it.
		t.Error("exit 78 reported as a gate failure; warden said it could not run")
	}
	if !errors.Is(err, ports.ErrToolMissing) {
		t.Fatalf("err = %v, want ports.ErrToolMissing", err)
	}
}

// The first containerized onboarding run stopped here: warden said "fix: npm
// ci" in its own terms, and nothing told the operator that in kiln the install
// is prove.setup. A box has no developer to run npm ci by hand in a worktree
// it throws away.
func TestAGateThatCouldNotRunPointsAtProveSetup(t *testing.T) {
	fake := fakeRepo().On("warden run pre-push", execx.Response{
		ExitCode: 78,
		Stderr:   "step test could not run: its toolchain or dependencies are not installed",
	})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})
	if err == nil || !strings.Contains(err.Error(), "prove.setup") {
		t.Errorf("err = %v, want it to name prove.setup", err)
	}
}

// With a setup already configured, the hint would send the operator in a
// circle: their install ran and the gate still lacked something.
func TestAGateThatCouldNotRunDespiteSetupDoesNotRepeatTheHint(t *testing.T) {
	fake := fakeRepo().On("warden run pre-push", execx.Response{ExitCode: 78})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Setup: "npm ci",
	})
	if !errors.Is(err, ports.ErrToolMissing) {
		t.Fatalf("err = %v, want ports.ErrToolMissing", err)
	}
	if strings.Contains(err.Error(), "prove.setup") {
		t.Errorf("err = %v, suggests a setup that is already configured", err)
	}
}

// warden exits 4 when the gate passed and its note could not be published.
// That is neither a verdict against the commit nor a broken box: kiln decides
// what it means once it knows whether a note was expected anywhere.
func TestAPassingGateWhoseNoteWasNotPublishedIsSaidSo(t *testing.T) {
	fake := fakeRepo().On("warden run pre-push", execx.Response{
		ExitCode: 4,
		Stderr:   "warden: provenance=local push_performed=false",
	})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})
	if !errors.Is(err, ports.ErrGatePassedUnpublished) {
		t.Fatalf("err = %v, want ports.ErrGatePassedUnpublished", err)
	}
	if errors.Is(err, ports.ErrGateFailed) {
		t.Error("exit 4 reported as a gate failure; warden said the gate passed")
	}
}

// 75 is EX_TEMPFAIL: another process held a machine-global lock. Nothing is
// wrong with the change and nothing is missing from the box.
func TestContentionIsNotAGateFailure(t *testing.T) {
	fake := fakeRepo().On("warden run pre-push", execx.Response{
		ExitCode: 75,
		Stderr:   "another process holds the lock",
	})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})

	if errors.Is(err, ports.ErrGateFailed) {
		t.Error("exit 75 reported as a gate failure; the gate never ran")
	}
	if !errors.Is(err, ports.ErrGateUnavailable) {
		t.Fatalf("err = %v, want ports.ErrGateUnavailable", err)
	}
}

// The ordinary rejection must keep reading as one.
func TestAGateRejectionStillReadsAsOne(t *testing.T) {
	fake := fakeRepo().On("warden run pre-push", execx.Response{ExitCode: 1, Stderr: "lint failed"})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})

	if !errors.Is(err, ports.ErrGateFailed) {
		t.Fatalf("err = %v, want ports.ErrGateFailed", err)
	}
	if errors.Is(err, ports.ErrToolMissing) || errors.Is(err, ports.ErrGateUnavailable) {
		t.Error("a genuine rejection was excused as an environment problem")
	}
}

// prove.setup installs the commit's own dependencies in the worktree before
// the gate. Materialising the clone's node_modules gates a pull request
// against whatever the clone last installed: a box's clone holding a PR
// branch's @forge/api 8 failed every other PR's type check, and passed the
// PR that had put it there.
func TestSetupRunsInTheWorktreeBeforeTheGate(t *testing.T) {
	fake := fakeRepo()
	if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Setup: "npm ci",
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}

	setup, gate := fake.Find("sh -c npm ci"), fake.Find("warden run pre-push")
	if setup == nil || gate == nil {
		t.Fatalf("want setup and gate to run: %s", fake.Transcript())
	}
	if setup.Dir != gate.Dir || setup.Dir == "/repo" {
		t.Errorf("setup ran in %q, gate in %q; both belong in the worktree", setup.Dir, gate.Dir)
	}
	lines := fake.Lines()
	if slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "sh -c") }) >
		slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "warden run") }) {
		t.Errorf("setup must run before the gate: %s", fake.Transcript())
	}
}

// A failed install never looked at the commit — the registry was down, or the
// box has no network — so it must not read as the commit failing its gate.
func TestASetupFailureIsNotAGateFailure(t *testing.T) {
	fake := fakeRepo().On("sh -c", execx.Response{ExitCode: 1, Stderr: "npm ERR! network"})

	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Setup: "npm ci",
	})
	if !errors.Is(err, ports.ErrToolMissing) || errors.Is(err, ports.ErrGateFailed) {
		t.Fatalf("err = %v, want ports.ErrToolMissing and not a gate failure", err)
	}
	if !strings.Contains(err.Error(), "prove.setup") {
		t.Errorf("the error should name prove.setup, got %v", err)
	}
	if fake.Ran("warden run pre-push") {
		t.Error("the gate ran after its setup failed")
	}
}

// Setup is code from the commit, exactly like the gate, so on a fork it runs
// under the same scrubbed environment.
func TestForkSetupRunsScrubbed(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_secret")

	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: untrusted, Setup: "npm ci",
	})

	cmd := fake.Find("sh -c")
	if cmd == nil {
		t.Fatalf("setup not run: %s", fake.Transcript())
	}
	if cmd.Env == nil || slices.ContainsFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "GITHUB_TOKEN=") }) {
		t.Error("a fork's setup ran with the operator's credentials")
	}
}

// Every command from the commit runs confined when the run holds no secrets:
// setup, the gate and the scanner alike (#66 split 7). The worktree is the
// writable root, and the untrusted Go cache is the only other writable path.
func TestAnUntrustedRunAsksForConfinementOfEveryCommand(t *testing.T) {
	fake := fakeRepo()
	w := NewWarden(fake, "warden", "nox")
	w.GoCache = "/var/kiln/go-build/box"
	_ = w.Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: untrusted, Nox: true, Setup: "npm ci",
	})

	for _, prefix := range []string{"sh -c", "warden run pre-push", "nox scan"} {
		cmd := fake.Find(prefix)
		if cmd == nil {
			t.Fatalf("%s not run: %s", prefix, fake.Transcript())
		}
		if cmd.Confine == nil {
			t.Fatalf("%s ran unconfined on an untrusted run", prefix)
		}
		if cmd.Confine.Root != cmd.Dir {
			t.Errorf("%s: confine root %q, want the worktree %q", prefix, cmd.Confine.Root, cmd.Dir)
		}
		want := []string{"/var/kiln/go-build/box-untrusted"}
		if prefix == "warden run pre-push" {
			// Plus the throwaway warden key, which is never the box's
			// (TestAForkRunIsNeverSignedWithThePinnedKey).
			want = append(want, lookup(cmd.Env, "WARDEN_CONFIG_DIR"))
		}
		if !slices.Equal(cmd.Confine.Writable, want) {
			t.Errorf("%s: writable %q, want only the untrusted cache %q", prefix, cmd.Confine.Writable, want)
		}
	}
}

func TestATrustedRunIsNotConfined(t *testing.T) {
	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Nox: true, Setup: "npm ci",
	})
	for _, c := range fake.Calls() {
		if c.Confine != nil {
			t.Errorf("%s: a trusted run was confined", c.String())
		}
	}
}

// A gate that passed but could not publish its note (warden exit 4) still
// gets its scanner: a nox finding fails the prove, and only a clean scan
// leaves the unpublished note as the result. For every kind of run.
func TestAPassingGateWhoseNoteWasNotPublishedStillRunsTheScanner(t *testing.T) {
	for name, run := range map[string]struct {
		policy  isolation.Policy
		private bool
	}{
		"a private tree": {policy: sameRepositoryPR, private: true},
		"a fork":         {policy: untrusted},
		"a trusted run":  {policy: trusted},
	} {
		for scan, finding := range map[string]bool{"a nox finding": true, "a clean scan": false} {
			t.Run(name+", "+scan, func(t *testing.T) {
				fake := fakeRepo().On("warden run pre-push", execx.Response{ExitCode: 4})
				if finding {
					fake.On("nox scan", execx.Response{ExitCode: 1, Stderr: "1 critical finding"})
				}
				w := NewWarden(fake, "warden", "nox")
				w.OwnRepositories = func(isolation.Policy) bool { return run.private }

				err := w.Prove(t.Context(), ports.ProveRequest{
					RepoDir: "/repo", SHA: "abc123", Policy: run.policy, Nox: true,
				})

				if !fake.Ran("nox scan") {
					t.Fatalf("the scanner never ran:\n%s", fake.Transcript())
				}
				switch {
				case finding && !errors.Is(err, ports.ErrGateFailed):
					t.Errorf("err = %v, want the scanner's finding to fail the prove", err)
				case finding && errors.Is(err, ports.ErrGatePassedUnpublished):
					t.Errorf("err = %v: a finding reported as a passing gate", err)
				case !finding && !errors.Is(err, ports.ErrGatePassedUnpublished):
					t.Errorf("err = %v, want the unpublished note, as without a scanner", err)
				}
			})
		}
	}
}

// sameRepositoryPR is a pull request from the repository itself: confined,
// and its note trusted where one is expected.
var sameRepositoryPR = isolation.For(isolation.EventPullRequest, false)

// Reading HEAD after the setup blames the commit only for what the commit
// did: a HEAD that moved, or a git that answered and refused. A run that
// was cancelled, or a git that was killed or never started, is the
// machine's, as a failed setup is (#350 review).
func TestReadingHEADAfterTheSetupBlamesTheCommitOnlyForItsOwnDoing(t *testing.T) {
	for name, c := range map[string]struct {
		answer  func(cancel context.CancelFunc) (execx.Result, error)
		commits bool  // the commit's failure (ErrGateFailed)
		machine error // the error it must be instead
	}{
		"HEAD moved": {
			answer:  func(context.CancelFunc) (execx.Result, error) { return execx.Result{Stdout: "def456\n"}, nil },
			commits: true,
		},
		"git refused": {
			answer: func(context.CancelFunc) (execx.Result, error) {
				return execx.Result{ExitCode: 128}, &execx.ExitError{Cmd: "git rev-parse", Code: 128}
			},
			commits: true,
		},
		"the run was cancelled": {
			answer: func(cancel context.CancelFunc) (execx.Result, error) {
				cancel()
				return execx.Result{}, context.Canceled
			},
			machine: context.Canceled,
		},
		"git could not start": {
			answer: func(context.CancelFunc) (execx.Result, error) {
				return execx.Result{}, errors.New("fork/exec git: resource temporarily unavailable")
			},
			machine: ports.ErrToolMissing,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fake := fakeRepo().On("git --git-dir=", execx.Response{Fn: func(cmd execx.Cmd) (execx.Result, error) {
				if slices.Contains(cmd.Args, "rev-parse") && slices.Contains(cmd.Args, "HEAD") {
					return c.answer(cancel)
				}
				return execx.Result{}, nil
			}})

			err := NewWarden(fake, "warden", "nox").Prove(ctx, ports.ProveRequest{
				RepoDir: "/repo", SHA: "abc123", Policy: trusted, Setup: "true",
			})

			if fake.Ran("warden run pre-push") {
				t.Error("the gate ran")
			}
			if got := errors.Is(err, ports.ErrGateFailed); got != c.commits {
				t.Errorf("err = %v: the commit's failure %v, want %v", err, got, c.commits)
			}
			if c.machine != nil && !errors.Is(err, c.machine) {
				t.Errorf("err = %v, want %v", err, c.machine)
			}
		})
	}
}

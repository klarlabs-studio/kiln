package refusal

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/forge"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

type fakeForge struct {
	heads    map[string]string
	pulls    []forge.Pull
	approved map[int]bool
	pullsErr error
}

func (f *fakeForge) BranchHead(_ context.Context, branch string) (string, error) {
	sha, ok := f.heads[branch]
	if !ok {
		return "", errors.New("no such branch")
	}
	return sha, nil
}

func (f *fakeForge) ListOpenPulls(context.Context) ([]forge.Pull, error) { return f.pulls, f.pullsErr }

func (f *fakeForge) ForkApproved(_ context.Context, number int, _ string) (bool, error) {
	return f.approved[number], nil
}

type fakeRefusals struct {
	told []string
	fail map[string]bool
}

func (f *fakeRefusals) Refused(_ context.Context, sha string, _ ports.Refusal) error {
	if f.fail[sha] {
		return errors.New("forge down")
	}
	f.told = append(f.told, sha)
	return nil
}

// brokenLedger is a ledger that cannot be read.
type brokenLedger struct{ *store.Memory }

func (brokenLedger) List() ([]*run.Run, error) {
	return nil, errors.New("state.json: unexpected end of JSON input")
}

// empty is a box whose ledger holds no run.
func empty() Box { return Box{Ledger: store.NewMemory()} }

func (f *fakeRefusals) MayRun() error { return nil }

// pipeline routes push and pull_request to prove, as a box's does.
func pipeline(ref, forks string, pulls *bool) config.Pipeline {
	p := routed("push", "pull_request")
	p.Watch.Ref, p.Watch.Forks, p.Watch.PullRequests = ref, forks, pulls
	return p
}

// routed is a pipeline that routes events, and only those, to prove.
func routed(events ...string) config.Pipeline {
	var p config.Pipeline
	for _, e := range events {
		switch e {
		case "push":
			p.On.Push = []config.Step{config.StepProve}
		case "pull_request":
			p.On.PullRequest = []config.Step{config.StepProve}
		}
	}
	return p
}

func box() *fakeForge {
	return &fakeForge{
		heads: map[string]string{"main": "m1", "release": "r1"},
		pulls: []forge.Pull{
			{Number: 1, HeadSHA: "p1"},
			{Number: 2, HeadSHA: "f2", Fork: true},
			{Number: 3, HeadSHA: "f3", Fork: true},
			{Number: 4, HeadSHA: "p4", Draft: true},
		},
		approved: map[int]bool{3: true},
	}
}

// #351: the commits a refusing box tells are the ones it would have built:
// the watched branch, its own pull requests, drafts too, and the forks it
// admits; never a fork it would not build.
func TestARefusalIsToldOnTheCommitsTheBoxWouldHaveBuilt(t *testing.T) {
	no := false
	for name, c := range map[string]struct {
		pipeline     config.Pipeline
		branchesOnly bool
		want         []string
	}{
		"default: approved forks": {pipeline("", "", nil), false, []string{"m1", "p1", "f3", "p4"}},
		"every fork":              {pipeline("", config.ForksAll, nil), false, []string{"m1", "p1", "f2", "f3", "p4"}},
		"no forks":                {pipeline("", config.ForksOff, nil), false, []string{"m1", "p1", "p4"}},
		"another branch":          {pipeline("release", config.ForksOff, nil), false, []string{"r1", "p1", "p4"}},
		"no pull requests":        {pipeline("", "", &no), false, []string{"m1"}},
		"poll: branches only":     {pipeline("", config.ForksAll, nil), true, []string{"m1"}},
	} {
		t.Run(name, func(t *testing.T) {
			told := &fakeRefusals{}
			if err := Report(t.Context(), box(), told, empty(), c.pipeline, c.branchesOnly, ports.RefusalTools); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(told.told, c.want) {
				t.Errorf("told %v, want %v", told.told, c.want)
			}
		})
	}
}

// One commit the forge would not take keeps nobody else from being told,
// and the error says so.
func TestOneFailedCommitDoesNotSilenceTheOthers(t *testing.T) {
	told := &fakeRefusals{fail: map[string]bool{"m1": true}}
	err := Report(t.Context(), box(), told, empty(), pipeline("", config.ForksOff, nil), false, ports.RefusalTools)
	if err == nil {
		t.Error("a failed commit was not reported")
	}
	if !slices.Equal(told.told, []string{"p1", "p4"}) {
		t.Errorf("told %v, want the pull requests still", told.told)
	}
}

// Without the pull requests the branch is still told.
func TestTheBranchIsToldWhenThePullRequestsCannotBeListed(t *testing.T) {
	f := box()
	f.pullsErr = errors.New("rate limited")
	told := &fakeRefusals{}
	if err := Report(t.Context(), f, told, empty(), pipeline("", "", nil), false, ports.RefusalTools); err == nil {
		t.Error("the listing's failure was not reported")
	}
	if !slices.Equal(told.told, []string{"m1"}) {
		t.Errorf("told %v, want the branch", told.told)
	}
}

// #354 review, point 1: a head the box already built, or that failed on
// its own merits, is not told: its own check stands, and a refusal's
// failed one would stay after the acknowledgement, since the box does not
// build it again. A head never built, or that failed for the box's
// reasons, is told.
func TestOnlyCommitsThatWaitOnTheBoxAreTold(t *testing.T) {
	ledger := store.NewMemory()
	save := func(id, sha, ref string, phase run.Phase, cause run.Cause, load *run.Load) {
		r := &run.Run{ID: id, SHA: sha, Ref: ref, Phase: phase, Cause: cause, Load: load,
			StartedAt: time.Now(), FinishedAt: time.Now(), Inputs: "inputs"}
		if err := ledger.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	f := &fakeForge{
		heads: map[string]string{"main": "built"},
		pulls: []forge.Pull{
			{Number: 1, HeadSHA: "settled"},
			{Number: 2, HeadSHA: "environment"},
			{Number: 3, HeadSHA: "new"},
			{Number: 4, HeadSHA: "gatedriven"},
			{Number: 5, HeadSHA: "provenance"},
		},
	}
	save("r1", "built", "refs/heads/main", run.PhaseSucceeded, "", nil)
	save("r2", "settled", "refs/pull/1/head", run.PhaseFailed, run.CauseCommit, nil)
	save("r3", "environment", "refs/pull/2/head", run.PhaseFailed, run.CauseEnvironment, nil)
	save("r4", "gatedriven", "refs/pull/4/head", run.PhaseFailed, run.CauseEnvironment, &run.Load{GateDriven: true})
	save("r5", "provenance", "refs/pull/5/head", run.PhaseFailed, run.CauseProvenance, nil)

	told := &fakeRefusals{}
	if err := Report(t.Context(), f, told, Box{Ledger: ledger}, pipeline("", config.ForksOff, nil), false, ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if want := []string{"environment", "new", "provenance"}; !slices.Equal(told.told, want) {
		t.Errorf("told %v, want %v", told.told, want)
	}
}

// #354 second review, point 1: an event the pipeline does not route to
// prove is not told: its run would prove nothing, and the failed check
// would stay.
func TestAnEventWithoutProveIsNotTold(t *testing.T) {
	for name, c := range map[string]struct {
		events []string
		want   []string
	}{
		"push only":          {[]string{"push"}, []string{"m1"}},
		"pull requests only": {[]string{"pull_request"}, []string{"p1", "p4"}},
		"neither":            {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			p := routed(c.events...)
			p.Watch.Forks = config.ForksOff
			told := &fakeRefusals{}
			if err := Report(t.Context(), box(), told, empty(), p, false, ports.RefusalTools); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(told.told, c.want) {
				t.Errorf("told %v, want %v", told.told, c.want)
			}
		})
	}
}

// #354 second review, point 3: a ledger that cannot be read does not count
// as "never built": nothing is told, and the error says so.
func TestAnUnreadableLedgerTellsNothing(t *testing.T) {
	told := &fakeRefusals{}
	err := Report(t.Context(), box(), told, Box{Ledger: brokenLedger{store.NewMemory()}}, pipeline("", config.ForksOff, nil), false, ports.RefusalTools)
	if err == nil {
		t.Error("an unreadable ledger was not reported")
	}
	if len(told.told) != 0 {
		t.Errorf("told %v from a ledger that could not be read", told.told)
	}
}

package refusal

import (
	"context"
	"errors"
	"slices"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/forge"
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

func (f *fakeRefusals) MayRun() error { return nil }

func pipeline(ref, forks string, pulls *bool) config.Pipeline {
	var p config.Pipeline
	p.Watch.Ref, p.Watch.Forks, p.Watch.PullRequests = ref, forks, pulls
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
			if err := Report(t.Context(), box(), told, c.pipeline, c.branchesOnly, ports.RefusalTools); err != nil {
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
	err := Report(t.Context(), box(), told, pipeline("", config.ForksOff, nil), false, ports.RefusalTools)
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
	if err := Report(t.Context(), f, told, pipeline("", "", nil), false, ports.RefusalTools); err == nil {
		t.Error("the listing's failure was not reported")
	}
	if !slices.Equal(told.told, []string{"m1"}) {
		t.Errorf("told %v, want the branch", told.told)
	}
}

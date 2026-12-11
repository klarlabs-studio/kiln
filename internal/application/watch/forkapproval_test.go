package watch

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/forge"
)

// approvingForge also answers whether a maintainer approved a fork's head.
type approvingForge struct {
	fakeForge
	approved map[int]string // PR number → the head SHA a maintainer approved
	err      error
	asked    int
}

func (a *approvingForge) ForkApproved(_ context.Context, number int, sha string) (bool, error) {
	a.asked++
	if a.err != nil {
		return false, a.err
	}
	return a.approved[number] == sha, nil
}

// forkPR puts an open fork pull request #7 on the upstream and returns its
// head.
func forkPR(t *testing.T, f *fixture) string {
	t.Helper()
	f.alreadyWatching(t)
	sha := f.upstream.Commit("from a stranger", "x.txt", "x\n")
	f.upstream.Git("update-ref", "refs/pull/7/head", sha)
	f.upstream.Git("reset", "--hard", "HEAD~1")
	return sha
}

func tick(t *testing.T, f *fixture) []Job {
	t.Helper()
	res, err := f.watcher.Once(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	return res.Discovered
}

// A fork's code runs on the box as the operator's user. By default it runs
// only once a maintainer approved that exact head (#140).
func TestAForkPullRequestIsNotBuiltWithoutApproval(t *testing.T) {
	f := newFixture(t)
	forkPR(t, f)
	f.watcher.Forge = &approvingForge{fakeForge: fakeForge{open: []forge.Pull{{Number: 7, Fork: true}}}}

	if jobs := tick(t, f); hasRef(jobs, "refs/pull/7/head") {
		t.Errorf("an unapproved fork was built: %+v", jobs)
	}
}

// An approval is of a commit. A push after it is new code nobody approved.
func TestAnApprovalOfAnOlderHeadDoesNotCount(t *testing.T) {
	f := newFixture(t)
	forkPR(t, f)
	f.watcher.Forge = &approvingForge{
		fakeForge: fakeForge{open: []forge.Pull{{Number: 7, Fork: true}}},
		approved:  map[int]string{7: "0000000000000000000000000000000000000000"},
	}
	if jobs := tick(t, f); hasRef(jobs, "refs/pull/7/head") {
		t.Errorf("a fork was built on an approval of another head: %+v", jobs)
	}
}

func TestAnApprovedForkIsBuiltAsAFork(t *testing.T) {
	f := newFixture(t)
	sha := forkPR(t, f)
	f.watcher.Forge = &approvingForge{
		fakeForge: fakeForge{open: []forge.Pull{{Number: 7, Fork: true}}},
		approved:  map[int]string{7: sha},
	}
	jobs := tick(t, f)
	job, ok := findJob(jobs, "refs/pull/7/head")
	if !ok {
		t.Fatalf("an approved fork was not built: %+v", jobs)
	}
	if !job.Fork {
		t.Error("an approved fork was built as same-repo; approval admits it, it does not trust it")
	}
}

func TestApprovalLookupErrorMeansNotApproved(t *testing.T) {
	f := newFixture(t)
	forkPR(t, f)
	f.watcher.Forge = &approvingForge{
		fakeForge: fakeForge{open: []forge.Pull{{Number: 7, Fork: true}}},
		err:       errors.New("api down"),
	}
	if jobs := tick(t, f); hasRef(jobs, "refs/pull/7/head") {
		t.Errorf("a fork was built when its approval could not be checked: %+v", jobs)
	}
}

// A forge that cannot answer the question (no approval support, or no
// token) admits no fork under the default.
func TestAForgeThatCannotCheckApprovalAdmitsNoFork(t *testing.T) {
	f := newFixture(t)
	forkPR(t, f)
	f.watcher.Forge = &fakeForge{open: []forge.Pull{{Number: 7, Fork: true}}}
	if jobs := tick(t, f); hasRef(jobs, "refs/pull/7/head") {
		t.Errorf("a fork was built with no way to check approval: %+v", jobs)
	}
}

func TestATokenlessBoxBuildsNoUnknownPullRequestByDefault(t *testing.T) {
	f := newFixture(t)
	forkPR(t, f)
	f.watcher.Forge = nil
	if jobs := tick(t, f); hasRef(jobs, "refs/pull/7/head") {
		t.Errorf("an unknown pull request, which may be a fork, was built: %+v", jobs)
	}
}

func TestForksSetting(t *testing.T) {
	for _, tt := range []struct {
		setting string
		build   bool
	}{{"all", true}, {"off", false}} {
		t.Run(tt.setting, func(t *testing.T) {
			f := newFixture(t)
			sha := forkPR(t, f)
			f.watcher.Pipeline.Watch.Forks = tt.setting
			f.watcher.Forge = &approvingForge{
				fakeForge: fakeForge{open: []forge.Pull{{Number: 7, Fork: true}}},
				approved:  map[int]string{7: sha}, // approved, so "off" is really off
			}
			if got := hasRef(tick(t, f), "refs/pull/7/head"); got != tt.build {
				t.Errorf("forks: %s built = %v, want %v", tt.setting, got, tt.build)
			}
		})
	}
}

// Same-repo pull requests are not forks and need no approval.
func TestASameRepoPullRequestNeedsNoApproval(t *testing.T) {
	f := newFixture(t)
	forkPR(t, f)
	f.watcher.Forge = &approvingForge{fakeForge: fakeForge{open: []forge.Pull{{Number: 7, Fork: false}}}}
	if jobs := tick(t, f); !hasRef(jobs, "refs/pull/7/head") {
		t.Errorf("a same-repo pull request was held for approval: %+v", jobs)
	}
}

func findJob(jobs []Job, ref string) (Job, bool) {
	for _, j := range jobs {
		if j.Ref == ref {
			return j, true
		}
	}
	return Job{}, false
}

package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/pipelinefile"
)

// lagCheckout is a box checkout whose distance from its watched branch and
// whose plans the test sets.
type lagCheckout struct {
	plan      config.Pipeline
	dirty     bool
	behind    int
	tip       string
	tipErr    error
	readErr   error
	asked     []string
	tipPlan   config.Pipeline
	tipNoPlan bool
	planErr   error
}

func (c *lagCheckout) Pipeline(context.Context, string) (ports.CheckoutPipeline, error) {
	return ports.CheckoutPipeline{Pipeline: c.plan, Head: "abc", Dirty: c.dirty}, c.readErr
}

func (c *lagCheckout) Tip(_ context.Context, _, remote, branch string) (string, error) {
	c.asked = append(c.asked, remote+"/"+branch)
	return c.tip, c.tipErr
}

func (c *lagCheckout) Behind(context.Context, string, string, string) (int, error) {
	return c.behind, c.tipErr
}

func (c *lagCheckout) PipelineAt(_ context.Context, _, sha string) (config.Pipeline, error) {
	switch {
	case c.planErr != nil:
		return config.Pipeline{}, c.planErr
	case c.tipNoPlan:
		return config.Pipeline{}, config.ErrNotFound
	}
	return c.tipPlan, nil
}

func lagPlan(images ...string) config.Pipeline {
	p := config.Pipeline{Watch: config.Watch{Remote: "origin", Ref: "main"}}
	for _, i := range images {
		p.Publish = append(p.Publish, config.Artifact{Kind: config.KindImage, Image: i})
	}
	return p
}

// kiln never moves a box checkout, and its .kiln.yaml still governs pull
// requests, scheduled tasks, tags and the watch settings (ADR 0009): doctor
// says how far it lags its watched branch at the pinned remote, whether its
// plan differs from the branch tip's (naming what differs), and how to
// fast-forward. It moves nothing (#378).
func TestDoctorSaysHowFarTheCheckoutLagsItsWatchedBranch(t *testing.T) {
	const dir = "/boxes/app"
	for _, tc := range []struct {
		name  string
		c     *lagCheckout
		level string
		want  []string
		not   []string
	}{
		{
			name:  "level",
			c:     &lagCheckout{plan: lagPlan("api"), tip: "t1", tipPlan: lagPlan("api")},
			level: "ok", want: []string{"box checkout is level with origin/main"},
		},
		{
			name:  "behind, same plan",
			c:     &lagCheckout{plan: lagPlan("api"), behind: 3, tip: "t1", tipPlan: lagPlan("api")},
			level: "warn",
			want: []string{"box checkout is 3 commits behind origin/main", "its plan is the same",
				"git -C /boxes/app merge --ff-only origin/main"},
			not: []string{"differs"},
		},
		{
			name:  "behind, another plan",
			c:     &lagCheckout{plan: lagPlan("api", "migrate"), behind: 59, tip: "t1", tipPlan: lagPlan("api")},
			level: "warn",
			want: []string{"box checkout is 59 commits behind origin/main",
				"publish: image migrate only in the checkout's plan",
				"pull requests, scheduled tasks and tags follow the checkout's plan",
				"git -C /boxes/app merge --ff-only origin/main"},
		},
		{
			name:  "the tip carries no plan",
			c:     &lagCheckout{plan: lagPlan("api"), behind: 2, tip: "t1", tipNoPlan: true},
			level: "warn",
			want:  []string{"box checkout is 2 commits behind origin/main", "origin/main carries no .kiln.yaml"},
		},
		{
			name:  "the remote cannot be asked",
			c:     &lagCheckout{plan: lagPlan("api"), tipErr: errors.New("could not resolve host")},
			level: "?",
			want:  []string{"whether the box checkout lags origin/main cannot be told", "could not resolve host"},
			not:   []string{"level with"},
		},
		{
			name:  "the tip's plan cannot be read",
			c:     &lagCheckout{plan: lagPlan("api"), behind: 1, tip: "t1", planErr: errors.New("yaml: bad")},
			level: "warn",
			want:  []string{"box checkout is 1 commit behind origin/main", "plan cannot be read", "yaml: bad"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r doctorReport
			r.checkCheckoutLag(t.Context(), dir, tc.c, tc.c)
			out := r.String()
			if !reportHas(out, tc.level, tc.want[0]) {
				t.Fatalf("no %q line starting %q:\n%s", tc.level, tc.want[0], out)
			}
			for _, w := range tc.want[1:] {
				if !strings.Contains(out, w) {
					t.Errorf("doctor does not say %q:\n%s", w, out)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(out, n) {
					t.Errorf("doctor says %q:\n%s", n, out)
				}
			}
		})
	}
}

// A .kiln.yaml with uncommitted changes is not the file at HEAD: doctor says
// so, behind or not.
func TestDoctorNamesAnUncommittedPlan(t *testing.T) {
	c := &lagCheckout{plan: lagPlan("api"), dirty: true, tip: "t1", tipPlan: lagPlan("api")}
	var r doctorReport
	r.checkCheckoutLag(t.Context(), "/boxes/app", c, c)
	if !reportHas(r.String(), "warn", "box checkout's .kiln.yaml has uncommitted changes") {
		t.Errorf("doctor does not name the uncommitted plan:\n%s", r.String())
	}
}

// The branch is the one the checkout's own watch block names.
func TestDoctorAsksTheBranchTheCheckoutWatches(t *testing.T) {
	p := lagPlan("api")
	p.Watch = config.Watch{Remote: "upstream", Ref: "trunk"}
	c := &lagCheckout{plan: p, tip: "t1", tipPlan: p}
	var r doctorReport
	r.checkCheckoutLag(t.Context(), "/boxes/app", c, c)
	if len(c.asked) == 0 || c.asked[0] != "upstream/trunk" {
		t.Errorf("asked %v, want upstream/trunk", c.asked)
	}
}

// The box's own checkout reader is one doctor can ask.
var _ lagChecker = pipelinefile.Checkout{}

// kiln doctor in a box clone that lags its watched branch names the lag and
// what its plan misses, from the pinned remote (#378).
func TestDoctorInALaggingCloneNamesTheLag(t *testing.T) {
	upstream := repoWith(t, publishingPipeline)
	box := upstream.Clone(t)
	upstream.Commit("drop the image", ".kiln.yaml", strings.Replace(publishingPipeline, "glossa-api", "glossa-web", 1))
	box.Git("fetch", "-q", "origin")
	t.Chdir(box.Dir)
	t.Setenv("KILN_REMOTE_URL", box.Git("remote", "get-url", "origin"))

	out, _, _ := capture(t, "doctor")
	for _, want := range []string{"box checkout is 1 commit behind origin/main", "only in the checkout's plan"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
}

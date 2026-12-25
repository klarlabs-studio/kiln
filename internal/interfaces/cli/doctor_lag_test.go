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

const lagTip = "0123456789abcdef0123456789abcdef01234567"

// lagCheckout is a box checkout whose distance from its watched branch and
// whose plans the test sets.
type lagCheckout struct {
	plan          config.Pipeline
	dirty         bool
	ahead, behind int
	tip, url      string
	tipErr        error
	distErr       error
	readErr       error
	asked         []string
	tipsAsked     int
	tipPlan       config.Pipeline
	tipNoPlan     bool
	planErr       error
}

func (c *lagCheckout) Pipeline(context.Context, string) (ports.CheckoutPipeline, error) {
	return ports.CheckoutPipeline{Pipeline: c.plan, Head: "abc", Dirty: c.dirty}, c.readErr
}

func (c *lagCheckout) Tip(_ context.Context, _, remote, branch string) (string, error) {
	c.asked = append(c.asked, remote+"/"+branch)
	c.tipsAsked++
	return c.tip, c.tipErr
}

func (c *lagCheckout) Distance(_ context.Context, _, to string) (int, int, error) {
	if to != c.tip {
		return 0, 0, errors.New("counted to another commit than the tip asked for")
	}
	return c.ahead, c.behind, c.distErr
}

func (c *lagCheckout) RemoteURL() string { return c.url }

func (c *lagCheckout) PipelineAt(_ context.Context, _, sha string) (config.Pipeline, error) {
	switch {
	case sha != c.tip:
		return config.Pipeline{}, errors.New("read the plan of another commit than the tip")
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

func lagged(c *lagCheckout) *lagCheckout {
	if c.tip == "" {
		c.tip = lagTip
	}
	if c.url == "" {
		c.url = "https://github.com/example/app.git"
	}
	return c
}

// The fast-forward doctor suggests fetches the pinned URL and merges the
// exact commit it looked at, every value quoted for the shell.
const lagFix = "git -C /boxes/app fetch https://github.com/example/app.git refs/heads/main && " +
	"git -C /boxes/app merge --ff-only " + lagTip

// kiln never moves a box checkout, and its .kiln.yaml still governs pull
// requests, scheduled tasks, tags and the watch settings (ADR 0009): doctor
// says how far it is from its watched branch at the pinned remote, whether
// its plan differs from the branch tip's (naming what differs), and how to
// fast-forward when that can work. It moves nothing (#378).
func TestDoctorSaysHowFarTheCheckoutIsFromItsWatchedBranch(t *testing.T) {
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
			c:     lagged(&lagCheckout{plan: lagPlan("api"), tipPlan: lagPlan("api")}),
			level: "ok", want: []string{"box checkout is level with origin/main"},
		},
		{
			name:  "behind, same plan",
			c:     lagged(&lagCheckout{plan: lagPlan("api"), behind: 3, tipPlan: lagPlan("api")}),
			level: "warn",
			want:  []string{"box checkout is 3 commits behind origin/main", "its plan is the same", lagFix},
			not:   []string{"differs"},
		},
		{
			name:  "behind, another plan",
			c:     lagged(&lagCheckout{plan: lagPlan("api", "migrate"), behind: 59, tipPlan: lagPlan("api")}),
			level: "warn",
			want: []string{"box checkout is 59 commits behind origin/main",
				"publish: image migrate only in the checkout's plan",
				"pull requests, scheduled tasks and tags follow the checkout's plan", lagFix},
		},
		{
			name:  "ahead, another plan",
			c:     lagged(&lagCheckout{plan: lagPlan("api", "migrate"), ahead: 2, tipPlan: lagPlan("api")}),
			level: "warn",
			want: []string{"box checkout is 2 commits ahead of origin/main", "its plan may differ",
				"publish: image migrate only in the checkout's plan"},
			not: []string{"merge --ff-only", "level with"},
		},
		{
			name:  "diverged",
			c:     lagged(&lagCheckout{plan: lagPlan("api"), ahead: 1, behind: 4, tipPlan: lagPlan("api")}),
			level: "warn",
			want:  []string{"box checkout has diverged from origin/main (1 commit ahead, 4 behind)", "cannot be fast-forwarded"},
			not:   []string{"merge --ff-only"},
		},
		{
			name:  "the tip carries no plan",
			c:     lagged(&lagCheckout{plan: lagPlan("api"), behind: 2, tipNoPlan: true}),
			level: "warn",
			want:  []string{"box checkout is 2 commits behind origin/main", "origin/main carries no .kiln.yaml"},
		},
		{
			name:  "the remote cannot be asked",
			c:     lagged(&lagCheckout{plan: lagPlan("api"), tipErr: errors.New("could not resolve host")}),
			level: "?",
			want:  []string{"whether the box checkout lags origin/main cannot be told", "could not resolve host"},
			not:   []string{"level with"},
		},
		{
			name:  "the tip's plan cannot be read",
			c:     lagged(&lagCheckout{plan: lagPlan("api"), behind: 1, planErr: errors.New("yaml: bad")}),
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
			if tc.c.tipsAsked > 1 {
				t.Errorf("asked the remote for the tip %d times, want once", tc.c.tipsAsked)
			}
		})
	}
}

// Every value in the suggested command is one shell word: a branch, a
// directory or a URL holding ;, $ or a space cannot run anything. A URL with
// credentials is printed without them.
func TestDoctorsFastForwardQuotesEveryValue(t *testing.T) {
	p := lagPlan("api")
	p.Watch = config.Watch{Remote: "up;stream", Ref: "rel$(id)"}
	c := lagged(&lagCheckout{plan: p, behind: 1, tipPlan: p, url: "https://tok:secret@example.com/a b.git"})
	var r doctorReport
	r.checkCheckoutLag(t.Context(), "/boxes/my app", c, c)
	out := r.String()
	want := "git -C '/boxes/my app' fetch 'https://example.com/a b.git' 'refs/heads/rel$(id)' && " +
		"git -C '/boxes/my app' merge --ff-only " + lagTip
	if !strings.Contains(out, want) {
		t.Errorf("doctor does not suggest %q:\n%s", want, out)
	}
	if strings.Contains(out, "secret") || strings.Contains(out, "tok:") {
		t.Errorf("doctor prints the URL's credentials:\n%s", out)
	}
}

// A .kiln.yaml with uncommitted changes is not the file at HEAD: doctor says
// so, behind or not.
func TestDoctorNamesAnUncommittedPlan(t *testing.T) {
	c := lagged(&lagCheckout{plan: lagPlan("api"), dirty: true, tipPlan: lagPlan("api")})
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
	c := lagged(&lagCheckout{plan: p, tipPlan: p})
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
	for _, want := range []string{"box checkout is 1 commit behind origin/main", "only in the checkout's plan",
		"merge --ff-only " + upstream.Head()} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
}

// Only an http(s) URL's user and password are credentials (boot refuses
// them, #288 review); an ssh user name is how the box connects, and an @ in
// the path is part of it.
func TestWithoutCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"https://tok:secret@example.com/a.git": "https://example.com/a.git",
		"https://x-access-token@example.com/a": "https://example.com/a",
		"https://example.com/org/@scope/a.git": "https://example.com/org/@scope/a.git",
		"ssh://git@github.com/example/a.git":   "ssh://git@github.com/example/a.git",
		"git@github.com:example/a.git":         "git@github.com:example/a.git",
		"/srv/git/a.git":                       "/srv/git/a.git",
	} {
		if got := withoutCredentials(in); got != want {
			t.Errorf("withoutCredentials(%q) = %q, want %q", in, got, want)
		}
	}
}

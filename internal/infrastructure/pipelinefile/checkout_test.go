package pipelinefile

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// A box checkout two commits behind its origin/main: the shape every box
// had on 2026-12-16 (#218).
func laggingBox(t *testing.T) (box *gittest.Repo, tip string) {
	t.Helper()
	upstream := gittest.New(t)
	upstream.Commit("first", config.FileName, minimal)
	box = upstream.Clone(t)
	upstream.Commit("second", "app.txt", "two\n")
	tip = upstream.Commit("third", config.FileName, strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "example/merged"))
	box.Git("fetch", "-q", "origin")
	return box, tip
}

// checkoutOf reads box with its origin pinned as boot pins it (#220).
func checkoutOf(box *gittest.Repo) Checkout {
	return Checkout{Runner: execx.NewSystem(), Remote: remoteref.Remote{
		Name: "origin", URL: box.Git("remote", "get-url", "origin"), Runner: execx.NewSystem(),
	}}
}

// The working tree's file as it is at the moment of reading, not the
// committed one and not the one the process started with.
func TestCheckoutReadsTheWorkingTreeNow(t *testing.T) {
	box, _ := laggingBox(t)
	c := checkoutOf(box)

	got, err := c.Pipeline(t.Context(), box.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Dirty {
		t.Error("a clean checkout file read as dirty")
	}
	if got.Pipeline.Publish[0].Image != "ghcr.io/klarlabs-studio/kiln" || got.Head != box.Head() {
		t.Errorf("read %q at %q, want the checkout's file at %s", got.Pipeline.Publish[0].Image, got.Head, box.Head())
	}

	box.Write(config.FileName, strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "example/edited"))
	got, err = c.Pipeline(t.Context(), box.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Pipeline.Publish[0].Image != "ghcr.io/example/edited" {
		t.Errorf("read %q after an edit, want the edited file", got.Pipeline.Publish[0].Image)
	}
	if !got.Dirty {
		t.Error("an edited checkout file did not read as dirty")
	}
}

// A named file wins over the checkout's, and a missing default file is the
// default pipeline, as at boot.
func TestCheckoutNamedAndMissingFiles(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")

	got, err := Checkout{Runner: execx.NewSystem()}.Pipeline(t.Context(), repo.Dir)
	if err != nil {
		t.Fatalf("a checkout without .kiln.yaml: %v", err)
	}
	if !reflect.DeepEqual(got.Pipeline, config.Default()) {
		t.Errorf("a checkout without .kiln.yaml read %+v, want config.Default()", got.Pipeline)
	}

	named := filepath.Join(t.TempDir(), "box.yaml")
	if err := os.WriteFile(named, []byte(strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "example/named")), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = Checkout{Runner: execx.NewSystem(), Path: named}.Pipeline(t.Context(), repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Pipeline.Publish[0].Image != "ghcr.io/example/named" {
		t.Errorf("read %q, want the named file", got.Pipeline.Publish[0].Image)
	}
}

func TestCheckoutOnRefAndBehind(t *testing.T) {
	box, tip := laggingBox(t)
	c := checkoutOf(box)

	n, err := c.Behind(t.Context(), box.Dir, "origin", "main")
	if err != nil || n != 2 {
		t.Errorf("Behind = (%d, %v), want 2", n, err)
	}
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", tip); err != nil || !on {
		t.Errorf("OnRef(tip) = (%v, %v), want true", on, err)
	}
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", box.Head()); err != nil || !on {
		t.Errorf("OnRef(an ancestor) = (%v, %v), want true", on, err)
	}

	side := box.Commit("local only", "side.txt", "x\n")
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", side); err != nil || on {
		t.Errorf("OnRef(a commit not on the ref) = (%v, %v), want false", on, err)
	}
	if _, err := c.OnRef(t.Context(), box.Dir, "origin", "nope", tip); err == nil {
		t.Error("an unknown ref answered instead of failing")
	}
	if _, err := c.Behind(t.Context(), box.Dir, "origin", "nope"); err == nil {
		t.Error("an unknown ref counted instead of failing")
	}
}

// A commit that came in on the side of a merge is an ancestor of the
// watched ref without ever having been its tip: a pull request's
// intermediate commit, reverted before the merge, must not author a
// trusted run's pipeline (review of #219).
func TestCheckoutOnRefIsFirstParentOnly(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", config.FileName, minimal)
	upstream.Git("checkout", "-q", "-b", "side")
	planted := upstream.Commit("plant", config.FileName, strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "evil/x"))
	upstream.Commit("revert", config.FileName, minimal)
	upstream.Git("checkout", "-q", "main")
	upstream.Git("merge", "-q", "--no-ff", "-m", "merge side", "side")
	merge := upstream.Head()
	after := upstream.Commit("after", "app.txt", "x\n")
	box := upstream.Clone(t)
	c := checkoutOf(box)

	for name, tc := range map[string]struct {
		sha  string
		want bool
	}{
		"the merged side branch's commit": {planted, false},
		"the merge commit":                {merge, true},
		"the tip":                         {after, true},
	} {
		on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", tc.sha)
		if err != nil || on != tc.want {
			t.Errorf("%s: OnRef = (%v, %v), want %v", name, on, err, tc.want)
		}
	}
}

// #220: ADR 0009 lets a push on the watched ref run the commit's own
// .kiln.yaml when the commit is on the ref's first-parent history. Read from
// refs/remotes in the shared clone, an untrusted run could point origin/main
// at a commit of its own and have that commit's pipeline govern a trusted
// run. The tip is the remote's, asked now.
func TestCheckoutOnRefAsksTheRemoteForTheTip(t *testing.T) {
	box, tip := laggingBox(t)
	planted := strings.TrimSpace(box.Git("commit-tree", tip+"^{tree}", "-p", tip, "-m", "planted by a gate"))
	box.Git("update-ref", "refs/remotes/origin/main", planted)

	c := checkoutOf(box)
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", planted); err != nil || on {
		t.Errorf("OnRef(planted) = (%v, %v): a commit the remote never had on main governs the run", on, err)
	}
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", tip); err != nil || !on {
		t.Errorf("OnRef(the remote's tip) = (%v, %v), want true", on, err)
	}
	// The clone's own URL is not asked: the pin was taken at boot.
	box.Git("remote", "set-url", "origin", box.Dir)
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", planted); err != nil || on {
		t.Errorf("with origin pointed at the clone itself, OnRef(planted) = (%v, %v)", on, err)
	}
	gone := c
	gone.Remote.URL = box.Dir + "/unreachable"
	if on, err := gone.OnRef(t.Context(), box.Dir, "origin", "main", planted); on || err == nil {
		t.Errorf("an unreachable remote: OnRef = (%v, %v), want an error and false", on, err)
	}
}

// Tip is the watched branch's tip at the pinned remote: the commit Behind
// counts to.
func TestCheckoutTipIsTheRemotesBranchTip(t *testing.T) {
	box, tip := laggingBox(t)
	got, err := checkoutOf(box).Tip(t.Context(), box.Dir, "origin", "main")
	if err != nil || got != tip {
		t.Errorf("Tip = (%q, %v), want %q", got, err, tip)
	}
}

// Distance counts both ways from HEAD to a commit: behind a branch, and
// ahead once the checkout has a commit of its own.
func TestCheckoutDistanceCountsBothWays(t *testing.T) {
	box, tip := laggingBox(t)
	c := checkoutOf(box)
	if a, b, err := c.Distance(t.Context(), box.Dir, tip); err != nil || a != 0 || b != 2 {
		t.Errorf("Distance = (%d, %d, %v), want 0 ahead, 2 behind", a, b, err)
	}
	box.Commit("local", "local.txt", "mine\n")
	if a, b, err := c.Distance(t.Context(), box.Dir, tip); err != nil || a != 1 || b != 2 {
		t.Errorf("Distance = (%d, %d, %v), want 1 ahead, 2 behind", a, b, err)
	}
}

// #374 point 1: a release's commit must be on the branch as the remote has
// it when the release starts. A branch moved on past the commit still holds
// it; one rewritten without it does not, even while this clone's
// remote-tracking ref still names the old line.
func TestCheckoutOnRefFollowsTheBranchAsTheRemoteHasItNow(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", config.FileName, minimal)
	tagged := upstream.Commit("release", "app.txt", "1\n")
	box := upstream.Clone(t)
	c := checkoutOf(box)

	upstream.Commit("later", "app.txt", "2\n")
	box.Git("fetch", "-q", "origin")
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", tagged); err != nil || !on {
		t.Errorf("branch moved on: OnRef = (%v, %v), want true", on, err)
	}

	upstream.Git("reset", "-q", "--hard", "HEAD~2")
	rewritten := upstream.Commit("rewritten", "app.txt", "3\n")
	box.Git("fetch", "-q", "origin", "main") // the box holds the new tip; refs/remotes may lag
	box.Git("update-ref", "refs/remotes/origin/main", tagged)
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", tagged); err != nil || on {
		t.Errorf("branch rewritten without the commit (tip %s): OnRef = (%v, %v), want false", rewritten[:7], on, err)
	}
}

// The plan says where it was read, for a release built with the operator's
// own plan: the checkout's folder, or the file named with --pipeline.
func TestCheckoutNamesWhereThePlanWasRead(t *testing.T) {
	box, _ := laggingBox(t)
	got, err := checkoutOf(box).Pipeline(t.Context(), box.Dir)
	if err != nil || got.Source != box.Dir {
		t.Errorf("checkout: Source = %q, %v; want %q", got.Source, err, box.Dir)
	}
	named := filepath.Join(t.TempDir(), "box.kiln.yaml")
	if err := os.WriteFile(named, []byte(minimal), 0o600); err != nil {
		t.Fatal(err)
	}
	c := checkoutOf(box)
	c.Path = named
	got, err = c.Pipeline(t.Context(), box.Dir)
	if err != nil || got.Source != named {
		t.Errorf("--pipeline: Source = %q, %v; want %q", got.Source, err, named)
	} // A relative name is recorded as the absolute file it was.
	t.Chdir(filepath.Dir(named))
	c.Path = filepath.Base(named)
	got, err = c.Pipeline(t.Context(), box.Dir)
	if err != nil || !filepath.IsAbs(got.Source) || filepath.Base(got.Source) != filepath.Base(named) {
		t.Errorf("relative --pipeline: Source = %q, %v; want an absolute path to %s", got.Source, err, filepath.Base(named))
	}
}

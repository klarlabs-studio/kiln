package provenance

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// watchedOn is the basis of a box cloned from origin, as boot pins it: the
// remote is asked by the operator's URL, never the clone's.
func watchedOn(origin *gittest.Repo) watchedBasis {
	sys := execx.NewSystem()
	return watchedBasis{Runner: sys, Remote: remoteref.Remote{Name: "origin", URL: origin.Dir, Runner: sys}}
}

// The trusted anchor is the watched branch's tip as the pinned remote names
// it (#269). With no earlier tip known, the push base is the commit's merge
// base with it when that lies below the commit on its first-parent line (an
// open branch measures from its fork point), and the commit's first parent
// otherwise (#276): never the commit itself, whose diff would be empty.
func TestTheBasisIsTheRemotesTipAndAPushBaseBelowTheCommit(t *testing.T) {
	origin := gittest.New(t)
	first := origin.Commit("first", "a.txt", "a\n")
	second := origin.Commit("second", "b.txt", "b\n")
	origin.Git("checkout", "-q", "-b", "feature")
	change := origin.Commit("the change", "f.txt", "f\n")
	origin.Git("checkout", "-q", "main")
	moved := origin.Commit("main moved", "c.txt", "c\n")
	origin.Git("merge", "-q", "--no-ff", "-m", "merge feature", "feature")
	merged := origin.Head()
	// A branch still open, forked at second.
	origin.Git("checkout", "-q", "-b", "open", second)
	open := origin.Commit("still open", "o.txt", "o\n")
	origin.Git("checkout", "-q", "main")
	box := origin.Clone(t)
	box.Git("fetch", "-q", "origin", "open")
	w := watchedOn(origin)

	for name, c := range map[string]struct{ sha, base string }{
		"the tip itself":          {merged, moved},
		"an older commit of main": {second, first},
		"main's first commit":     {first, ""},
		"a merged feature commit": {change, second},
		"an open branch":          {open, second},
		"main before the merge":   {moved, second},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := w.of(t.Context(), box.Dir, c.sha, "origin", "main", true, "")
			if err != nil {
				t.Fatal(err)
			}
			if got.Anchor != merged || got.PushBase != c.base {
				t.Errorf("basis = %+v, want anchor %s and push base %.7s", got, merged[:7], c.base)
			}
		})
	}
	// Without a push base asked, none is computed.
	if got, err := w.of(t.Context(), box.Dir, change, "origin", "main", false, ""); err != nil || got.PushBase != "" || got.Anchor != merged {
		t.Errorf("anchor alone = %+v, %v", got, err)
	}
}

// A commit with no history in common with the watched branch has no push
// base: warden measures from the empty tree, as the gate does.
func TestNoCommonHistoryMeansNoPushBase(t *testing.T) {
	origin := gittest.New(t)
	tip := origin.Commit("first", "a.txt", "a\n")
	box := origin.Clone(t)
	box.Git("checkout", "-q", "--orphan", "unrelated")
	orphan := box.Commit("unrelated", "u.txt", "u\n")
	got, err := watchedOn(origin).of(t.Context(), box.Dir, orphan, "origin", "main", true, "")
	if err != nil || got.Anchor != tip || got.PushBase != "" {
		t.Errorf("basis = %+v, %v; want the tip and no push base", got, err)
	}
}

// Two merge bases (a criss-cross) are a question kiln does not guess at.
func TestSeveralMergeBasesRefuse(t *testing.T) {
	origin := gittest.New(t)
	origin.Commit("first", "a.txt", "a\n")
	origin.Git("checkout", "-q", "-b", "other")
	x := origin.Commit("x", "x.txt", "x\n")
	origin.Git("checkout", "-q", "main")
	y := origin.Commit("y", "y.txt", "y\n")
	origin.Git("checkout", "-q", "other")
	origin.Git("merge", "-q", "--no-ff", "-m", "y into other", y)
	origin.Git("checkout", "-q", "main")
	origin.Git("merge", "-q", "--no-ff", "-m", "x into main", x)
	box := origin.Clone(t)
	box.Git("checkout", "-q", "-b", "o", "origin/other")
	o := box.Commit("on other", "o.txt", "o\n")
	if _, err := watchedOn(origin).of(t.Context(), box.Dir, o, "origin", "main", true, ""); err == nil ||
		!strings.Contains(err.Error(), "merge bases") {
		t.Errorf("a criss-cross: err = %v, want a refusal naming the merge bases", err)
	}
}

// A tip the clone does not hold yet is fetched from the pinned URL, not
// from the URL the clone names, which an untrusted run can rewrite.
func TestATipTheCloneLacksIsFetchedFromThePinnedRemote(t *testing.T) {
	origin := gittest.New(t)
	first := origin.Commit("first", "a.txt", "a\n")
	box := origin.Clone(t)
	later := origin.Commit("later", "b.txt", "b\n")
	box.Git("remote", "set-url", "origin", t.TempDir())

	got, err := watchedOn(origin).of(t.Context(), box.Dir, later, "origin", "main", true, "")
	if err != nil || got.Anchor != later || got.PushBase != first {
		t.Fatalf("basis = %+v, %v; want the remote's new tip, fetched", got, err)
	}
	if typ := box.Git("cat-file", "-t", later); typ != "commit" {
		t.Errorf("the tip is not in the clone after the fetch: %q", typ)
	}
}

// What kiln cannot establish refuses: no such branch on the remote, a
// remote that cannot be asked, a tip whose object was substituted.
func TestABasisKilnCannotEstablishRefuses(t *testing.T) {
	origin := gittest.New(t)
	origin.Commit("first", "a.txt", "a\n")
	tip := origin.Commit("second", "b.txt", "b\n")
	box := origin.Clone(t)
	w := watchedOn(origin)

	if _, err := w.of(t.Context(), box.Dir, tip, "origin", "nosuch", true, ""); err == nil {
		t.Error("a branch the remote does not have: no error")
	}
	gone := watchedBasis{Runner: execx.NewSystem(), Remote: remoteref.Remote{Name: "origin", URL: t.TempDir() + "/gone", Runner: execx.NewSystem()}}
	if _, err := gone.of(t.Context(), box.Dir, tip, "origin", "main", true, ""); err == nil {
		t.Error("a remote that cannot be asked: no error")
	}
	if _, err := (watchedBasis{Runner: execx.NewSystem()}).of(t.Context(), box.Dir, tip, "origin", "main", true, ""); err == nil {
		t.Error("no pinned remote: no error")
	}
	// The tip's object in the clone holds another commit's bytes.
	forged := box.Git("commit-tree", box.Git("rev-parse", tip+"^{tree}"), "-m", "forged, no parents")
	box.Substitute(tip, forged)
	if _, err := w.of(t.Context(), box.Dir, tip, "origin", "main", true, ""); err == nil {
		t.Error("a substituted tip: no error")
	}
}

// The push base is the push's before (#276), as the forge recorded it
// (#279), when the commit's verified first-parent line passes through it.
// The line bounds it either way, so the measured diff always holds at least
// the commit's own change: a before above the commit, off the line (a
// force-push, a merge's other parent) or no commit at all falls through.
func TestThePushBaseIsThePushsBeforeWhenItIsBelowTheCommit(t *testing.T) {
	origin := gittest.New(t)
	first := origin.Commit("first", "a.txt", "a\n")
	second := origin.Commit("second", "b.txt", "b\n")
	third := origin.Commit("third", "c.txt", "c\n")
	origin.Git("checkout", "-q", "-b", "feature", first)
	feature := origin.Commit("feature", "risky/f.txt", "f\n")
	origin.Git("checkout", "-q", "main")
	origin.Git("merge", "-q", "--no-ff", "-m", "merge feature", "feature")
	merged := origin.Head()
	// A force-pushed branch: rewritten from second on.
	origin.Git("checkout", "-q", "-b", "rewritten", second)
	redone := origin.Commit("redone", "d.txt", "d\n")
	origin.Git("checkout", "-q", "main")
	box := origin.Clone(t)
	box.Git("fetch", "-q", "origin", "feature", "rewritten")
	w := watchedOn(origin)

	for name, c := range map[string]struct{ sha, since, base string }{
		"a single-commit push": {third, second, second},
		"a multi-commit push":  {third, first, first},
		"a new branch":         {feature, "", first},
		"a force-push":         {redone, third, second},
		// The old tip parted from the new history below where the branch
		// left main: measured from where the ref's own histories part.
		"a force-push from further back": {redone, feature, first},
		"the tip, last seen one":         {merged, third, third},
		// A merge commit's second parent is an ancestor too, but measuring
		// from it would hide what the merge brought in: not on the line.
		"a hint naming the merged branch": {merged, feature, third},
		// A rerun of an older commit after newer ones: the hint is a
		// descendant, so it says nothing about this commit's push.
		"a hint above the commit":  {second, third, first},
		"a hint that is no commit": {third, strings.Repeat("e", 40), second},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := w.of(t.Context(), box.Dir, c.sha, "origin", "main", true, c.since)
			if err != nil {
				t.Fatal(err)
			}
			if got.PushBase != c.base {
				t.Errorf("push base = %.7s, want %.7s", got.PushBase, c.base)
			}
		})
	}
	// The anchor alone never reads the hint.
	if got, err := w.of(t.Context(), box.Dir, third, "origin", "main", false, second); err != nil || got.PushBase != "" {
		t.Errorf("anchor alone = %+v, %v", got, err)
	}
}

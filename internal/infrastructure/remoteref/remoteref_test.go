package remoteref

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// rewritten is a box clone whose local refs an untrusted run has rewritten:
// origin/main, the local main and a tag now name a commit the remote never
// had on them (#220). Only the remote's own answer is the truth.
func rewritten(t *testing.T) (upstream, box *gittest.Repo, tip, planted string) {
	t.Helper()
	upstream = gittest.New(t)
	tip = upstream.Commit("first", "app.txt", "one\n")
	upstream.Tag("v1.0.0")
	box = upstream.Clone(t)
	box.Git("fetch", "-q", "origin", "+refs/tags/*:refs/tags/*")
	planted = box.Commit("planted by a pull request's gate", "app.txt", "two\n")
	box.Git("update-ref", "refs/remotes/origin/main", planted)
	box.Git("update-ref", "refs/heads/main", planted)
	box.Git("tag", "-f", "v1.0.0", planted)
	box.Git("tag", "v9.9.9", planted)
	return upstream, box, tip, planted
}

func TestTipAsksTheRemoteNotTheClone(t *testing.T) {
	_, box, tip, planted := rewritten(t)
	got, ok, err := Tip(t.Context(), execx.NewSystem(), box.Dir, "origin", "refs/heads/main")
	if err != nil || !ok {
		t.Fatalf("Tip: %q, %v, %v", got, ok, err)
	}
	if got == planted || got != tip {
		t.Fatalf("Tip = %s, want the remote's %s (the clone says %s)", got, tip, planted)
	}
}

func TestTagsArePeeledAndOnlyTheRemotes(t *testing.T) {
	_, box, tip, _ := rewritten(t)
	got, err := List(t.Context(), execx.NewSystem(), box.Dir, "origin", "refs/tags/*")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "refs/tags/v1.0.0" || got[0].SHA != tip {
		t.Fatalf("tags = %+v, want only v1.0.0 at %s: the clone's planted and moved tags are not the remote's", got, tip)
	}
}

// ls-remote matches a pattern against the tail of a ref: refs/heads/main also
// matches refs/heads/evil/refs/heads/main. Tip answers for the exact ref only.
func TestTipMatchesTheExactRefOnly(t *testing.T) {
	upstream, box, tip, _ := rewritten(t)
	decoy := upstream.Commit("decoy", "decoy.txt", "x\n")
	upstream.Git("update-ref", "refs/heads/evil/refs/heads/main", decoy)
	upstream.Git("reset", "-q", "--hard", tip)
	upstream.Git("update-ref", "refs/heads/main", tip)

	got, ok, err := Tip(t.Context(), execx.NewSystem(), box.Dir, "origin", "refs/heads/main")
	if err != nil || !ok || got != tip {
		t.Fatalf("Tip = %q, %v, %v; want %s", got, ok, err, tip)
	}
	if _, ok, err := Tip(t.Context(), execx.NewSystem(), box.Dir, "origin", "refs/heads/nope"); ok || err != nil {
		t.Fatalf("a branch the remote lacks: ok = %v, err = %v", ok, err)
	}
}

func TestAnUnreachableRemoteIsAnErrorNotAnAnswer(t *testing.T) {
	_, box, _, _ := rewritten(t)
	box.Git("remote", "set-url", "origin", box.Dir+"/does-not-exist")
	if _, ok, err := Tip(t.Context(), execx.NewSystem(), box.Dir, "origin", "refs/heads/main"); err == nil || ok {
		t.Fatalf("ok = %v, err = %v; want an error", ok, err)
	}
	if strings.TrimSpace(box.Git("rev-parse", "refs/remotes/origin/main")) == "" {
		t.Fatal("setup")
	}
}

// An annotated tag asked for by name peels to its commit, not to the tag
// object: the clone's checkout and warden's note are bound to the commit.
func TestTipPeelsAnAnnotatedTag(t *testing.T) {
	_, box, tip, _ := rewritten(t)
	got, ok, err := Tip(t.Context(), execx.NewSystem(), box.Dir, "origin", "refs/tags/v1.0.0")
	if err != nil || !ok || got != tip {
		t.Fatalf("Tip(v1.0.0) = %q, %v, %v; want the commit %s", got, ok, err, tip)
	}
}

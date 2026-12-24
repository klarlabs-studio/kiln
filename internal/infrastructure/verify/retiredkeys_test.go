package verify

import (
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// lastSigned is the last commit a retired gate key signed for.
const lastSigned = "d00dfeedd00dfeedd00dfeedd00dfeedd00dfeed"

// retiredOpts is a policy that names only the new gate key, and the old
// one as retired after lastSigned.
func retiredOpts(newKey, oldKey, dir string) Options {
	o := policyOpts(newKey)
	o.RetiredSourceKeys = []RetiredKey{{Key: oldKey, LastSigned: lastSigned}}
	o.RepoDir = dir
	return o
}

// #335: a summary the retired key signed is accepted only for lastSigned or
// an ancestor of it, which the clone's commit graph says.
func TestARetiredKeysSummaryIsBoundByItsLastSignedCommit(t *testing.T) {
	old, oldPub := gateKey(t)
	_, newPub := gateKey(t)
	for name, c := range map[string]struct {
		exit int
		want Status
		says string
	}{
		"an ancestor of last signed": {exit: 0, want: Pass, says: "or an ancestor of it"},
		"after its retirement":       {exit: 1, want: Fail, says: "is not " + short(lastSigned)},
		// git exits 128 for a commit the clone does not have: kiln cannot
		// tell, and says so rather than calling it not an ancestor.
		"a clone without the commits": {exit: 128, want: Fail, says: "could not say"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := gated(t, statement(t, nil), signedSummary(t, old, commit, "PASSED", wardenLevels))
			fake.On("git merge-base --is-ancestor", execx.Response{ExitCode: c.exit})
			report, _ := New(fake).Verify(t.Context(), retiredOpts(newPub, oldPub, "/clone"))
			got := link(report, "source gate")
			if got.Status != c.want {
				t.Fatalf("source gate = %s (%s), want %s", got.Status, got.Detail, c.want)
			}
			if !slices.ContainsFunc(fake.Calls(), func(call execx.Cmd) bool {
				return call.Name == "git" && call.Dir == "/clone" &&
					slices.Equal(call.Args, []string{"merge-base", "--is-ancestor", commit, lastSigned})
			}) {
				t.Errorf("the ancestry was not asked of the clone: %+v", fake.Calls())
			}
			if !strings.Contains(got.Detail, "retired") || !strings.Contains(got.Detail, short(lastSigned)) ||
				!strings.Contains(got.Detail, c.says) {
				t.Errorf("detail = %q, want the retired key and its last signed commit named", got.Detail)
			}
		})
	}
}

// Without a clone the bound cannot be checked: the summary is refused, and
// the message says to pass --dir <clone>.
func TestARetiredKeyNeedsAClone(t *testing.T) {
	old, oldPub := gateKey(t)
	_, newPub := gateKey(t)
	fake := gated(t, statement(t, nil), signedSummary(t, old, commit, "PASSED", wardenLevels))
	report, _ := New(fake).Verify(t.Context(), retiredOpts(newPub, oldPub, ""))
	got := link(report, "source gate")
	if got.Status != Fail || !strings.Contains(got.Detail, "--dir <clone>") {
		t.Fatalf("source gate = %s (%s), want a refusal asking for --dir <clone>", got.Status, got.Detail)
	}
	for _, call := range fake.Calls() {
		if call.Name == "git" {
			t.Errorf("asked git without a clone: %+v", call)
		}
	}
}

// The current key needs no clone and no ancestry, as before.
func TestTheCurrentKeyNeedsNoClone(t *testing.T) {
	cur, curPub := gateKey(t)
	_, oldPub := gateKey(t)
	fake := gated(t, statement(t, nil), signedSummary(t, cur, commit, "PASSED", wardenLevels))
	report, _ := New(fake).Verify(t.Context(), retiredOpts(curPub, oldPub, ""))
	if got := link(report, "source gate"); got.Status != Pass {
		t.Fatalf("source gate = %s (%s)", got.Status, got.Detail)
	}
}

package engine

import (
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// RedRerun reports whether building sha on ref now would be an automatic
// rerun of a red pull request head (#412): its latest finished run failed on
// its own merits (or under a kiln that recorded no cause), and nothing about
// the head changed. Such a rerun mostly comes back red again, so a box may hold it
// until no other build waits for the machine.
//
// Not a rerun: a push or a tag, a head never built or already built, a head
// that moved back after being superseded, a proof that only failed to
// publish, which a republish or the gate recovers, and a head red for the
// box's reasons: the rerun is its way back to green, already under the
// environment backoff, and holding it would keep it wrongly red.
func RedRerun(s ports.Ledger, sha, ref string) bool {
	if s == nil || !strings.HasPrefix(ref, "refs/pull/") || AlreadyBuilt(s, sha, ref) {
		return false
	}
	_, _, latest := failureHistory(s, sha, ref)
	if latest == nil {
		return false
	}
	switch latest.Cause {
	case run.CauseCommit, "":
		return true
	}
	return false
}

// ToolsRerun reports whether building sha on ref now would rerun a commit
// that is red on its own merits only because kiln's inputs, its tools among
// them, changed since its last run (#414). A tools update releases every
// such commit on every box at once, so a box runs one only when nothing
// else waits for the machine, and one at a time across the boxes.
//
// Not a tools rerun: a commit never built or already built, one whose last
// run ended for any other cause, one whose last run recorded no inputs, and
// one whose inputs did not change. A ledger that can't be read counts as
// one: the commit comes last rather than past the boxes' turn.
func ToolsRerun(s ports.Ledger, sha, ref, inputs string) bool {
	if s == nil || inputs == "" || AlreadyBuilt(s, sha, ref) {
		return false
	}
	runs, err := s.List()
	if err != nil {
		return true
	}
	var last *run.Run
	for _, r := range runs {
		if r == nil || r.SHA != sha || r.Ref != ref || !r.Phase.Terminal() {
			continue
		}
		if last == nil || finished(r).After(finished(last)) {
			last = r
		}
	}
	return last != nil && last.Phase == run.PhaseFailed && last.Cause == run.CauseCommit &&
		last.Inputs != "" && last.Inputs != inputs
}

package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

func failedWith(cause run.Cause) *run.Run {
	r := run.New("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "refs/pull/7/head", "pull_request", false, "o/r")
	r.Fail(errors.New("gate failed"))
	r.Cause = cause
	r.FinishedAt = r.StartedAt.Add(time.Minute)
	return r
}

// A failed run says whose failure it was, and so when it is retried
// (#194): the class is in the ledger, and `kiln status --json` has it, but
// the text said only "failed". Each line is asserted whole, written out, so
// neither a placeholder nor a drift from engine.Decide can pass.
func TestStatusSaysWhoseFailureItWas(t *testing.T) {
	refused := failedWith(run.CauseProvenance)
	refused.RepublishRefused = "the note is not a trusted proof"
	for name, c := range map[string]struct {
		r    *run.Run
		want string
	}{
		"commit": {failedWith(run.CauseCommit), "cause   the commit's: the gate or a task rejected it; " +
			"retried when the inputs (kiln, its tools, the pipeline) change, else after 24h"},
		"environment": {failedWith(run.CauseEnvironment), "cause   the box's (the host, the machine's load, " +
			"a missing tool): retried on the box's backoff, 15m doubling to 1h; after 6 in a row, every 24h; " +
			"after 3 in a row whose load the gate drove itself, not retried until the inputs change or 24h passes"},
		"provenance": {failedWith(run.CauseProvenance), "cause   publication only: the gate passed and its " +
			"proof was not published; republished without a gate when the box's note is a trusted proof under " +
			"the same inputs, else the gate runs again on the box's backoff, 15m doubling to 1h"},
		"provenance, republish refused": {refused, "cause   publication only: the gate passed and its proof " +
			"was not published; republishing it was refused, so the gate runs again on the box's backoff, " +
			"15m doubling to 1h"},
		"superseded": {failedWith(run.CauseSuperseded), "cause   superseded: its pull request head moved on; " +
			"nothing was learnt about the commit"},
		"none recorded": {failedWith(""), "cause   not recorded (a run from before kiln recorded causes): " +
			"retried on the box's backoff, 15m doubling to 1h"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			printStatus(IO{Out: &out, Err: &out}, c.r)
			line := ""
			for l := range strings.SplitSeq(out.String(), "\n") {
				if strings.HasPrefix(l, "cause ") {
					line = l
				}
			}
			if line != c.want {
				t.Errorf("cause line:\n got %q\nwant %q", line, c.want)
			}
		})
	}
}

// A run that did not fail has no cause to show.
func TestStatusShowsNoCauseForARunThatPassed(t *testing.T) {
	r := run.New("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "refs/heads/main", "push", false, "o/r")
	r.Succeed()
	var out bytes.Buffer
	printStatus(IO{Out: &out, Err: &out}, r)
	if strings.Contains(out.String(), "cause ") {
		t.Errorf("a passed run shows a cause:\n%s", out.String())
	}
}

// The list says it too, in a word, next to "failed".
func TestStatusListSaysTheCauseOfAFailure(t *testing.T) {
	s := store.NewMemory()
	for _, c := range []run.Cause{run.CauseCommit, run.CauseEnvironment} {
		if err := s.Save(failedWith(c)); err != nil {
			t.Fatal(err)
		}
	}
	path := t.TempDir() + "/state.json"
	f := store.NewFile(path)
	runs, _ := s.List()
	for _, r := range runs {
		if err := f.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := printList(IO{Out: &out, Err: &out}, f, 10, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"failed (commit)", "failed (environment)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list lacks %q:\n%s", want, out.String())
		}
	}
}

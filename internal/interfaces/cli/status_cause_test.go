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
// the text said only "failed".
func TestStatusSaysWhoseFailureItWas(t *testing.T) {
	for cause, want := range map[run.Cause]string{
		run.CauseCommit:      "the commit's",
		run.CauseEnvironment: "the box's",
		run.CauseProvenance:  "publication only",
		run.CauseSuperseded:  "superseded",
		"":                   "not recorded",
	} {
		t.Run(string(cause), func(t *testing.T) {
			var out bytes.Buffer
			printStatus(IO{Out: &out, Err: &out}, failedWith(cause))
			line := ""
			for l := range strings.SplitSeq(out.String(), "\n") {
				if strings.HasPrefix(l, "cause ") {
					line = l
				}
			}
			if !strings.Contains(line, want) {
				t.Errorf("cause line = %q, want it to say %q:\n%s", line, want, out.String())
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

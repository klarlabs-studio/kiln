package toolguard

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// onlyRecord is the one record in g's state directory.
func onlyRecord(t *testing.T, g *Guard) record {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(g.StateDir, "*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("records = %q, %v", paths, err)
	}
	rec, err := load(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// stateBytes is every file under the state directory, the archive of
// acknowledged records included, for a check that a report wrote nothing.
func stateBytes(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // test state
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out[rel] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func reportOf(t *testing.T, g *Guard) Report {
	t.Helper()
	before := stateBytes(t, g.StateDir)
	reports, err := g.Report(t.Context(), "")
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	after := stateBytes(t, g.StateDir)
	if len(before) != len(after) {
		t.Fatalf("the report changed the state directory: %d files before, %d after", len(before), len(after))
	}
	for name, b := range before {
		if !bytes.Equal(after[name], b) {
			t.Fatalf("the report rewrote %s", name)
		}
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want 1: %+v", len(reports), reports)
	}
	return reports[0]
}

func refused(r Report) []string {
	var out []string
	for _, p := range r.Refused {
		out = append(out, p.Path)
	}
	return out
}

// The record names the run it watched and how it ended, and the time its
// end was observed (#179): an inconclusive gate on a loaded machine is
// recorded as that, not as a failure or a pass.
func TestARecordSaysWhichRunItWatchedAndHowItEnded(t *testing.T) {
	bin, g := box(t)
	w, err := g.Watch(t.Context(), t.TempDir(), "20261221T214900Z-abc", true)
	if err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(bin, "git"), "planted git")
	if _, err := w.Finish(t.Context(), ports.OutcomeOversubscribed); err != nil {
		t.Fatal(err)
	}
	rec := onlyRecord(t, g)
	if rec.RunID != "20261221T214900Z-abc" || rec.Outcome != ports.OutcomeOversubscribed || rec.Finished.IsZero() {
		t.Errorf("record = run %q, outcome %q, finished %v; want the run, inconclusive, and its end",
			rec.RunID, rec.Outcome, rec.Finished)
	}
	r := reportOf(t, g)
	if r.Observation != ObservedToTheEnd || r.RunID != rec.RunID || r.Outcome != ports.OutcomeOversubscribed {
		t.Errorf("report = %+v", r)
	}
}

// A comparison at the run's end that cannot be made leaves the record as
// evidence that the end was not observed, with why, and still refuses:
// before, the record was left as it was at the start, indistinguishable
// from a run still going (#179).
func TestAnEndThatCouldNotBeComparedIsRecordedAndStillRefuses(t *testing.T) {
	bin, g := box(t)
	w, err := g.Watch(t.Context(), t.TempDir(), "run-1", false)
	if err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(bin, "git"), "planted git")
	if err := os.Chmod(bin, 0); err != nil {
		t.Fatal(err)
	}
	_, ferr := w.Finish(t.Context(), ports.OutcomeFailed)
	if err := os.Chmod(bin, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if ferr == nil {
		t.Fatal("Finish could not read the directory and said nothing")
	}
	rec := onlyRecord(t, g)
	if rec.Unobserved == "" || !rec.Finished.IsZero() || rec.RunID != "run-1" || rec.Outcome != ports.OutcomeFailed {
		t.Errorf("record = unobserved %q, finished %v, run %q, outcome %q", rec.Unobserved, rec.Finished, rec.RunID, rec.Outcome)
	}
	refuses(t, g, filepath.Join(bin, "git"))
	if r := reportOf(t, g); r.Observation != EndNotCompared || r.Note == "" {
		t.Errorf("report observation = %q (%q), want the end not compared, with why", r.Observation, r.Note)
	}
}

// kiln stopped before the run's end was compared (killed, crashed): the
// record has the run but no end, and says so; it refuses like any other.
func TestARunNeverObservedToItsEndSaysSo(t *testing.T) {
	bin, g := box(t)
	if _, err := g.Watch(t.Context(), t.TempDir(), "run-2", true); err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(bin, "git"), "planted git")
	refuses(t, g, filepath.Join(bin, "git"))
	if r := reportOf(t, g); r.Observation != NeverObserved || r.RunID != "run-2" || r.Outcome != "" {
		t.Errorf("report = %+v, want a run never observed to its end", r)
	}
}

// A record taken before #179 names no run and, before #173, no finish. Its
// provenance is unresolved: it still refuses, and the report says it is
// a legacy record rather than guessing.
func TestALegacyRecordStillRefusesAndIsNamedLegacy(t *testing.T) {
	bin, g := box(t)
	git := filepath.Join(bin, "git")
	fp, ok, err := fingerprintOf(git)
	if err != nil || !ok {
		t.Fatal(err)
	}
	legacy := map[string]any{
		"repo": "/boxes/netrun", "started": time.Now().Add(-time.Hour).UTC(), "lasting": true,
		"dirs": []string{bin}, "files": map[string]fingerprint{git: fp},
	}
	raw, _ := json.Marshal(legacy)
	if err := os.WriteFile(filepath.Join(g.StateDir, "legacy.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	exe(t, git, "planted git")
	refuses(t, g, git)
	r := reportOf(t, g)
	if r.Observation != Legacy || r.RunID != "" || !slices.Equal(refused(r), []string{git}) {
		t.Errorf("report = %+v, want a legacy record refusing %s", r, git)
	}
}

// The fault, then a signed vendor update after it: the update is no change,
// the fault still refuses, and the report keeps them apart. The report is
// read-only: the update it would accept is not written to the record.
func TestASignedUpgradeAfterTheFaultIsKeptApartFromIt(t *testing.T) {
	c := newClaudeBox(t)
	git := filepath.Join(c.bin, "git")
	w, err := c.g.Watch(t.Context(), t.TempDir(), "run-3", true)
	if err != nil {
		t.Fatal(err)
	}
	exe(t, git, "planted git")
	if changed, err := w.Finish(t.Context(), ports.OutcomeFailed); err != nil || !slices.Equal(changed, []string{git}) {
		t.Fatalf("Finish = %q, %v; want the plant", changed, err)
	}
	c.update(t, claudeFixture("2.1.350"), &claudeCode)

	r := reportOf(t, c.g)
	if !slices.Equal(refused(r), []string{git}) || !slices.Equal(r.Updates, []string{c.link}) {
		t.Errorf("report refused %q and would accept %q; want only %s refused, %s an update", refused(r), r.Updates, git, c.link)
	}
	err = c.g.Verify(t.Context())
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("Verify = %v, want the fault to refuse", err)
	}
	if bytes.Contains([]byte(err.Error()), []byte(c.link)) {
		t.Errorf("the refusal names the vendor update %s: %v", c.link, err)
	}
}

// For a refused link, the report says whether the file it ran when recorded
// is still there as recorded. That is a fact about the file, not about who
// changed the link: the report names no actor.
func TestTheReportSaysWhetherTheRecordedFileStillMatches(t *testing.T) {
	for name, c := range map[string]struct {
		after func(t *testing.T, x *codexBox)
		want  Backing
	}{
		"relinked to a new file; the old one untouched": {func(t *testing.T, x *codexBox) {
			next := filepath.Join(x.root, "releases", "2", "bin", "codex")
			exe(t, next, "codex 2")
			relink(t, next, x.link)
		}, BackingMatches},
		"the recorded file rewritten in place": {func(t *testing.T, x *codexBox) {
			time.Sleep(5 * time.Millisecond)
			exe(t, x.release, "codex 1, rewritten")
		}, BackingChanged},
		"the recorded file gone": {func(t *testing.T, x *codexBox) {
			next := filepath.Join(x.root, "releases", "2", "bin", "codex")
			exe(t, next, "codex 2")
			relink(t, next, x.link)
			if err := os.RemoveAll(filepath.Join(x.root, "releases", "1")); err != nil {
				t.Fatal(err)
			}
		}, BackingGone},
	} {
		t.Run(name, func(t *testing.T) {
			x := newCodexBox(t)
			watchAndFinish(t, x.g, func() {})
			c.after(t, x)
			r := reportOf(t, x.g)
			if len(r.Refused) != 1 || r.Refused[0].Path != x.link {
				t.Fatalf("refused = %+v, want %s", r.Refused, x.link)
			}
			p := r.Refused[0]
			if p.Backing != c.want {
				t.Errorf("backing = %q, want %q (recorded %s, now %s)", p.Backing, c.want, p.Recorded, p.Now)
			}
			if p.Recorded == "" || p.New {
				t.Errorf("the recorded file is not named: %+v", p)
			}
		})
	}
}

// A path that was not there when the record was taken has no recorded file
// to compare.
func TestANewPathHasNoRecordedFile(t *testing.T) {
	bin, g := box(t)
	watchAndFinish(t, g, func() {})
	exe(t, filepath.Join(bin, "docker"), "planted docker")
	r := reportOf(t, g)
	if len(r.Refused) != 1 || !r.Refused[0].New || r.Refused[0].Backing != BackingNone {
		t.Errorf("refused = %+v, want one new path with no recorded file", r.Refused)
	}
}

// An acknowledged fork record is a baseline the operator accepted, not a
// run observed to its end (#313 review): the report says so, and which
// run's record it replaced.
func TestAnAcknowledgedRecordIsAnAcceptedBaselineNotAnObservation(t *testing.T) {
	bin, g := box(t)
	w, err := g.Watch(t.Context(), t.TempDir(), "run-9", true)
	if err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(bin, "git"), "the operator's own upgrade")
	if _, err := w.Finish(t.Context(), ports.OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Ack(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	rec := onlyRecord(t, g)
	if rec.Acknowledged.IsZero() || rec.ReplacedRun != "run-9" || !rec.Finished.IsZero() {
		t.Errorf("record = acknowledged %v, replaced %q, finished %v; want the acceptance and run-9, and no finish",
			rec.Acknowledged, rec.ReplacedRun, rec.Finished)
	}
	r := reportOf(t, g)
	if r.Observation != BaselineAccepted || r.ReplacedRun != "run-9" || r.RunID != "" || r.Outcome != "" {
		t.Errorf("report = %+v, want a baseline the operator accepted, replacing run-9", r)
	}
	if strings.Contains(r.Note, "compared") || !strings.Contains(r.Note, "accepted by the operator") || !strings.Contains(r.Note, "run-9") {
		t.Errorf("note = %q", r.Note)
	}
}

// After an acknowledgement, a new change is placed against the accepted
// baseline, in the refusal and the report: never "after that run
// finished", since no run is behind the baseline.
func TestAChangeAfterAnAcknowledgementIsAfterTheAcceptedBaseline(t *testing.T) {
	bin, g := box(t)
	watchAndFinish(t, g, func() { exe(t, filepath.Join(bin, "git"), "an upgrade during the run") })
	if _, err := g.Ack(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	docker := filepath.Join(bin, "docker")
	exe(t, docker, "planted after the acknowledgement")

	err := g.Verify(t.Context())
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("Verify = %v, want the new change to refuse", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "after the baseline was accepted") || strings.Contains(msg, "after that run finished") ||
		!strings.Contains(msg, "accepted by the operator") {
		t.Errorf("refusal = %q, want the change placed after the accepted baseline", msg)
	}
	r := reportOf(t, g)
	if len(r.Refused) != 1 || r.Refused[0].Path != docker || !strings.Contains(r.Refused[0].When, "after the baseline was accepted") {
		t.Errorf("refused = %+v", r.Refused)
	}
}

// A record acknowledged before records said so has no run and a finish
// equal to its start, as the old acknowledgement wrote it. The report says
// it looks like an accepted baseline, and that the record does not say so
// itself; it claims nothing more.
func TestAnOldAcknowledgedRecordLooksAcceptedAndSaysSoCarefully(t *testing.T) {
	bin, g := box(t)
	git := filepath.Join(bin, "git")
	fp, ok, err := fingerprintOf(git)
	if err != nil || !ok {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	old := map[string]any{"repo": "/boxes/netrun", "started": at, "finished": at, "lasting": true,
		"dirs": []string{bin}, "files": map[string]fingerprint{git: fp}}
	raw, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(g.StateDir, "old.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(bin, "docker"), "a later change")
	refuses(t, g, filepath.Join(bin, "docker"))
	r := reportOf(t, g)
	if r.Observation != LooksAccepted || !strings.Contains(r.Note, "does not say so itself") {
		t.Errorf("report = %q (%q), want it to look like an accepted baseline, carefully", r.Observation, r.Note)
	}
	if strings.Contains(r.Note, "compared") {
		t.Errorf("note claims a comparison: %q", r.Note)
	}
}

// A record from before #179 with a finish but no run was observed to its
// end, and the report says the run is not recorded.
func TestAnObservedRecordWithoutARunSaysTheRunIsUnknown(t *testing.T) {
	bin, g := box(t)
	git := filepath.Join(bin, "git")
	fp, ok, err := fingerprintOf(git)
	if err != nil || !ok {
		t.Fatal(err)
	}
	started := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	old := map[string]any{"repo": "/boxes/netrun", "started": started, "finished": started.Add(4 * time.Minute),
		"lasting": true, "dirs": []string{bin}, "files": map[string]fingerprint{git: fp}}
	raw, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(g.StateDir, "observed.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	exe(t, git, "planted")
	r := reportOf(t, g)
	if r.Observation != ObservedToTheEnd || !strings.Contains(r.Note, "which run took it is not recorded") {
		t.Errorf("report = %q (%q), want observed, with the run unknown", r.Observation, r.Note)
	}
}

// Acknowledging an accepted baseline again keeps the run the first one
// replaced, and says the record it replaced was itself a baseline (#313
// re-review): the original run is not lost.
func TestAcknowledgingAnAcceptedBaselineAgainKeepsTheOriginalRun(t *testing.T) {
	bin, g := box(t)
	w, err := g.Watch(t.Context(), t.TempDir(), "run-9", true)
	if err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(bin, "git"), "an upgrade")
	if _, err := w.Finish(t.Context(), ports.OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Ack(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	exe(t, filepath.Join(bin, "docker"), "another upgrade")
	if _, err := g.Ack(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	rec := onlyRecord(t, g)
	if rec.ReplacedRun != "run-9" || !rec.ReplacedBaseline {
		t.Errorf("record = replaced %q, baseline %v; want run-9 kept and the earlier baseline named", rec.ReplacedRun, rec.ReplacedBaseline)
	}
	if r := reportOf(t, g); !strings.Contains(r.Note, "earlier accepted baseline") || !strings.Contains(r.Note, "run-9") {
		t.Errorf("note = %q", r.Note)
	}
}

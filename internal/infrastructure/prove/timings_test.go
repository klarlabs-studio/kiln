package prove

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// doc is a warden.timings/v1 document: two batches, the second parallel.
func doc(steps, batches string) string {
	return `{"schema":"warden.timings/v1","run_id":"r1","hook":"pre-push","outcome":"pass",` +
		`"timings":{"started_at":"","finished_at":"","duration_ms":900,"batches":[` + batches + `],"steps":[` + steps + `]}}`
}

const (
	okSteps = `{"step":"lint","batch":1,"status":"pass","outcome":"executed","duration_ms":300},` +
		`{"step":"test","batch":2,"status":"pass","outcome":"cached","duration_ms":0},` +
		`{"step":"vet","batch":2,"status":"not_run"}`
	okBatches = `{"index":1,"steps":["lint"],"parallel":false,"started_at":"","finished_at":"","duration_ms":350},` +
		`{"index":2,"steps":["test","vet"],"parallel":true,"started_at":"","finished_at":"","duration_ms":500}`
)

func writeDoc(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "timings.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestATimingsDocumentIsReadIntoStepsAndBatches(t *testing.T) {
	got := readTimings(writeDoc(t, doc(okSteps, okBatches)), time.Second)
	if got.Dropped != "" {
		t.Fatalf("dropped: %s", got.Dropped)
	}
	if len(got.Steps) != 3 || got.Steps[0].Step != "lint" || *got.Steps[0].DurationMS != 300 ||
		got.Steps[1].Outcome != "cached" || *got.Steps[1].DurationMS != 0 || got.Steps[2].DurationMS != nil {
		t.Errorf("steps = %+v", got.Steps)
	}
	if len(got.Batches) != 2 || !got.Batches[1].Parallel || got.Batches[1].DurationMS != 500 {
		t.Errorf("batches = %+v", got.Batches)
	}
}

// A step can replace the file with a FIFO (kiln would block on it), a link
// to another file, or a device (#192 review). Each is dropped, at once.
func TestATimingsFileThatIsNotARegularFileIsDropped(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	target := writeDoc(t, doc(okSteps, okBatches))
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"fifo": fifo, "symlink": link, "device": "/dev/null", "directory": dir} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		done := make(chan timingsRead, 1)
		go func() { done <- readTimings(path, time.Second) }()
		select {
		case got := <-done:
			if got.Dropped == "" || len(got.Steps) != 0 {
				t.Errorf("%s: read %+v, want it dropped", name, got)
			}
		case <-ctx.Done():
			t.Fatalf("%s: reading it blocked", name)
		}
		cancel()
	}
}

func TestAMissingTimingsFileRecordsNothingAndSaysSo(t *testing.T) {
	got := readTimings(filepath.Join(t.TempDir(), "none.json"), time.Second)
	if got.Dropped == "" || len(got.Steps) != 0 {
		t.Errorf("read %+v, want nothing, with a reason", got)
	}
}

// The document is the gate's to write: anything kiln cannot check against
// what it measured itself is dropped whole, and the reason is kiln's own
// words, never the document's.
func TestATimingsDocumentKilnCannotCheckIsDropped(t *testing.T) {
	step := func(name, status, outcome string, ms string) string {
		s := `{"step":` + name + `,"batch":1,"status":"` + status + `"`
		if outcome != "" {
			s += `,"outcome":"` + outcome + `"`
		}
		if ms != "" {
			s += `,"duration_ms":` + ms
		}
		return s + "}"
	}
	batch := `{"index":1,"steps":["a"],"parallel":false,"started_at":"","finished_at":"","duration_ms":100}`
	many := make([]string, 201)
	for i := range many {
		many[i] = step(`"s"`, "pass", "executed", "1")
	}
	for name, body := range map[string]string{
		"wrong schema":          strings.Replace(doc(okSteps, okBatches), "warden.timings/v1", "warden.timings/v2", 1),
		"not json":              "\x1b]0;pwned\x07",
		"too large":             doc(okSteps, okBatches) + strings.Repeat(" ", maxTimingsBytes),
		"201 steps":             doc(strings.Join(many, ","), batch),
		"negative duration":     doc(step(`"a"`, "pass", "executed", "-5"), batch),
		"a step past the phase": doc(step(`"a"`, "pass", "executed", "2500"), batch),
		"batches past the phase": doc(step(`"a"`, "pass", "executed", "10"),
			strings.Replace(okBatches, `"duration_ms":350`, `"duration_ms":1600`, 1)), // each fits; together 2100 ms > 2000
		"no timings":    `{"schema":"warden.timings/v1","run_id":"r1","hook":"pre-push","outcome":"pass"}`,
		"trailing data": doc(okSteps, okBatches) + `{"schema":"warden.timings/v1"}`,
		// warden collapses duplicate steps, so it never names one twice
		// (#331 review); nor may a renamed one take a plain step's name.
		"a step named twice": doc(step(`"a"`, "pass", "executed", "1")+","+step(`"a"`, "pass", "executed", "1"), batch),
		"a renamed step colliding": doc(step(`"a"`, "pass", "executed", "1")+","+step(`"a b"`, "pass", "executed", "1")+","+
			step(`"step-2"`, "pass", "executed", "1"), batch),
	} {
		got := readTimings(writeDoc(t, body), time.Second)
		if got.Dropped == "" || len(got.Steps) != 0 || len(got.Batches) != 0 {
			t.Errorf("%s: read %+v, want it dropped", name, got)
		}
		if strings.ContainsAny(got.Dropped, "\x1b\x07") || strings.Contains(got.Dropped, "pwned") {
			t.Errorf("%s: the reason carries the document's text: %q", name, got.Dropped)
		}
	}
}

// Step names come from the checkout's .warden.yaml. One that is not a plain
// word is recorded by its place, so no text of the gate's reaches the
// ledger.
func TestAStepNameThatIsNotAPlainWordIsReplaced(t *testing.T) {
	steps := `{"step":"lint","batch":1,"status":"pass","outcome":"executed","duration_ms":1},` +
		`{"step":"\u001b[31mred\nline","batch":1,"status":"pass","outcome":"executed","duration_ms":1},` +
		`{"step":"` + strings.Repeat("x", 65) + `","batch":1,"status":"pass","outcome":"executed","duration_ms":1}`
	batch := `{"index":1,"steps":[],"parallel":true,"started_at":"","finished_at":"","duration_ms":10}`
	got := readTimings(writeDoc(t, doc(steps, batch)), time.Second)
	if got.Dropped != "" {
		t.Fatalf("dropped: %s", got.Dropped)
	}
	if got.Steps[0].Step != "lint" || got.Steps[1].Step != "step-2" || got.Steps[2].Step != "step-3" {
		t.Errorf("names = %q, %q, %q", got.Steps[0].Step, got.Steps[1].Step, got.Steps[2].Step)
	}
}

// The file must be the gate's own: owned by the uid kiln runs it as, with
// one link.
func TestATimingsFileOwnedByAnotherUserOrLinkedTwiceIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		uid, nlink int
		regular    bool
		ok         bool
	}{
		"own regular file": {os.Getuid(), 1, true, true},
		"another uid":      {os.Getuid() + 1, 1, true, false},
		"two links":        {os.Getuid(), 2, true, false},
		"not regular":      {os.Getuid(), 1, false, false},
	} {
		if got := judgeTimingsFile(c.regular, c.uid, uint64(c.nlink), os.Getuid()) == ""; got != c.ok {
			t.Errorf("%s: accepted %v, want %v", name, got, c.ok)
		}
	}
}

// #358: warden 0.51.0 writes an advisory step (ADR 0017 there) with
// advisory as its status and its outcome. kiln keeps it as advisory, never
// as a pass or a failure, and keeps the run's other steps.
func TestAnAdvisoryStepIsReadAsAdvisory(t *testing.T) {
	// As warden 0.51.0 writes it: review is advisory and failed, the gate
	// passed.
	steps := `{"step":"lint","batch":1,"status":"pass","outcome":"executed","duration_ms":300},` +
		`{"step":"review","batch":2,"status":"advisory","outcome":"advisory","duration_ms":420}`
	batches := `{"index":1,"steps":["lint"],"parallel":false,"started_at":"","finished_at":"","duration_ms":310},` +
		`{"index":2,"steps":["review"],"parallel":false,"started_at":"","finished_at":"","duration_ms":430}`
	got := readTimings(writeDoc(t, doc(steps, batches)), time.Second)
	if got.Dropped != "" {
		t.Fatalf("dropped: %s", got.Dropped)
	}
	if len(got.Steps) != 2 || got.Steps[1].Step != "review" || got.Steps[1].Status != "advisory" ||
		got.Steps[1].Outcome != "advisory" || *got.Steps[1].DurationMS != 420 {
		t.Errorf("steps = %+v", got.Steps)
	}
}

// #358, warden ADR 0019: a status or outcome kiln does not know (a later
// warden's) is kept as "unknown", that word alone: the step stays, never
// read as passed, its other word and the other steps are kept, and no text
// of the document's reaches the ledger.
func TestAnUnknownStatusOrOutcomeIsKeptAsUnknown(t *testing.T) {
	steps := `{"step":"lint","batch":1,"status":"pass","outcome":"executed","duration_ms":300},` +
		`{"step":"a","batch":1,"status":"great\u001b]0;pwned","outcome":"executed","duration_ms":5},` +
		`{"step":"b","batch":1,"status":"pass","outcome":"free","duration_ms":6},` +
		`{"step":"c","batch":1,"status":"fail","outcome":"later","duration_ms":7}`
	batches := `{"index":1,"steps":["lint","a","b","c"],"parallel":true,"started_at":"","finished_at":"","duration_ms":310}`
	got := readTimings(writeDoc(t, doc(steps, batches)), time.Second)
	if got.Dropped != "" {
		t.Fatalf("dropped the whole document: %s", got.Dropped)
	}
	if len(got.Steps) != 4 || got.Steps[0].Status != "pass" || got.Steps[0].Outcome != "executed" {
		t.Fatalf("steps = %+v", got.Steps)
	}
	for i, want := range [][2]string{1: {"unknown", "executed"}, 2: {"pass", "unknown"}, 3: {"fail", "unknown"}} {
		if i == 0 {
			continue
		}
		s := got.Steps[i]
		if s.Status != want[0] || s.Outcome != want[1] || s.DurationMS == nil {
			t.Errorf("step %s = %+v, want status %q and outcome %q", s.Step, s, want[0], want[1])
		}
	}
}

// warden ADR 0019: a step warden stopped at its timeout is timed_out, a
// status kiln keeps as it is.
func TestATimedOutStepIsRead(t *testing.T) {
	steps := `{"step":"lint","batch":1,"status":"pass","outcome":"executed","duration_ms":300},` +
		`{"step":"slow","batch":2,"status":"timed_out","outcome":"executed","duration_ms":600}`
	batches := `{"index":1,"steps":["lint"],"parallel":false,"started_at":"","finished_at":"","duration_ms":310},` +
		`{"index":2,"steps":["slow"],"parallel":false,"started_at":"","finished_at":"","duration_ms":610}`
	got := readTimings(writeDoc(t, doc(steps, batches)), time.Second)
	if got.Dropped != "" {
		t.Fatalf("dropped: %s", got.Dropped)
	}
	if len(got.Steps) != 2 || got.Steps[1].Status != "timed_out" || got.Steps[1].Outcome != "executed" {
		t.Errorf("steps = %+v, want slow timed_out and executed", got.Steps)
	}
}

package refusal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// fakeChecks records what the box tells kiln's checks.
type fakeChecks struct {
	completed []string
	err       error
}

func (f *fakeChecks) Start(context.Context, string, string) error { return nil }

func (f *fakeChecks) Complete(_ context.Context, name, sha string, c ports.Conclusion, title, summary string) error {
	if f.err != nil {
		return f.err
	}
	f.completed = append(f.completed, strings.Join([]string{name, sha, string(c), title, summary}, "|"))
	return nil
}

// fakeForge is the forge's statuses and the commits' warden configs.
type fakeForge struct {
	configs  map[string]string            // ref -> .warden.yaml
	statuses map[string]map[string]string // sha -> context -> state
	created  []string
	asked    int
}

func (f *fakeForge) FileAt(_ context.Context, ref, path string) ([]byte, bool, error) {
	if path != ".warden.yaml" {
		return nil, false, nil
	}
	if ref == "" {
		ref = "main" // as GitHub reads an empty ref: the default branch
	}
	body, ok := f.configs[ref]
	return []byte(body), ok, nil
}

func (f *fakeForge) CommitStatus(_ context.Context, sha, statusContext string) (string, bool, error) {
	f.asked++
	state, ok := f.statuses[sha][statusContext]
	return state, ok, nil
}

func (f *fakeForge) CreateStatus(_ context.Context, sha, state, statusContext, description string) error {
	f.created = append(f.created, strings.Join([]string{sha, state, statusContext, description}, "|"))
	return nil
}

func notice(t *testing.T, checks *fakeChecks, forge *fakeForge) *Notice {
	t.Helper()
	now := time.Date(2026, 12, 22, 23, 17, 0, 0, time.UTC)
	return &Notice{
		Checks: checks, Forge: forge,
		Path:       filepath.Join(t.TempDir(), ".kiln", "refusal.json"),
		Now:        func() time.Time { return now },
		StatusFrom: "main",
	}
}

// #351: kiln's prove check fails on the commit, with the reason in general
// terms: nothing from the guard's own message, which names local paths.
func TestARefusedCommitsProveCheckFailsWithTheGeneralReason(t *testing.T) {
	checks, forge := &fakeChecks{}, &fakeForge{}
	n := notice(t, checks, forge)

	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if len(checks.completed) != 1 {
		t.Fatalf("completed %v, want one check", checks.completed)
	}
	got := checks.completed[0]
	for _, want := range []string{ports.NameProve + "|abc123|failure|", ports.RefusalTools.Reason, "kiln box ack-tools"} {
		if !strings.Contains(got, want) {
			t.Errorf("the check %q does not say %q", got, want)
		}
	}
	for _, local := range []string{"/Users/", "/home/", "/private/", "/tmp/", ".local/bin"} {
		if strings.Contains(got, local) {
			t.Errorf("the check names a local path (%s): %q", local, got)
		}
	}
}

// Where the watched branch's warden config turns warden's status on and
// nothing is posted under its context on the commit, that status waits as
// pending, under that context.
func TestAWardenStatusWaitsAsPendingWhereNoneExists(t *testing.T) {
	for name, c := range map[string]struct{ config, context string }{
		"the default context":  {"status:\n  enabled: true\n", "warden/gate"},
		"a context of its own": {"status:\n  enabled: true\n  context: gate/warden\n", "gate/warden"},
	} {
		t.Run(name, func(t *testing.T) {
			forge := &fakeForge{configs: map[string]string{"main": c.config}}
			n := notice(t, &fakeChecks{}, forge)
			for _, sha := range []string{"abc123", "def456"} {
				if err := n.Refused(t.Context(), sha, ports.RefusalTools); err != nil {
					t.Fatal(err)
				}
			}
			want := []string{"abc123|pending|" + c.context + "|", "def456|pending|" + c.context + "|"}
			if len(forge.created) != len(want) {
				t.Fatalf("created %v, want %v", forge.created, want)
			}
			for i, w := range want {
				if !strings.HasPrefix(forge.created[i], w) {
					t.Errorf("created %q, want it to start %q", forge.created[i], w)
				}
			}
		})
	}
}

// The refused commit's own warden config decides nothing: a fork's pull
// request writes it, and could name another required check's context, or
// turn on a status the repository never did (warden ADR 0015 §2.6).
func TestTheRefusedCommitsOwnWardenConfigDecidesNothing(t *testing.T) {
	forks := "status:\n  enabled: true\n  context: ci / Test\n"
	for name, c := range map[string]struct {
		main string
		want []string
	}{
		"the repository posts no status":   {"", nil},
		"the repository posts warden/gate": {"status:\n  enabled: true\n", []string{"fork1|pending|warden/gate|"}},
	} {
		t.Run(name, func(t *testing.T) {
			forge := &fakeForge{configs: map[string]string{"fork1": forks}}
			if c.main != "" {
				forge.configs["main"] = c.main
			}
			if err := notice(t, &fakeChecks{}, forge).Refused(t.Context(), "fork1", ports.RefusalTools); err != nil {
				t.Fatal(err)
			}
			if len(forge.created) != len(c.want) {
				t.Fatalf("created %v, want %v", forge.created, c.want)
			}
			for i, w := range c.want {
				if !strings.HasPrefix(forge.created[i], w) {
					t.Errorf("created %q, want it to start %q", forge.created[i], w)
				}
			}
		})
	}
}

// Never over a status that exists, whatever its state: warden's own, or
// one somebody else posted.
func TestAnExistingWardenStatusIsNeverOverwritten(t *testing.T) {
	for _, state := range []string{"success", "failure", "error", "pending"} {
		t.Run(state, func(t *testing.T) {
			forge := &fakeForge{
				configs:  map[string]string{"main": "status:\n  enabled: true\n"},
				statuses: map[string]map[string]string{"abc123": {"warden/gate": state}},
			}
			if err := notice(t, &fakeChecks{}, forge).Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
				t.Fatal(err)
			}
			if len(forge.created) != 0 {
				t.Errorf("posted %v over an existing %s status", forge.created, state)
			}
		})
	}
}

// Where the watched branch's config does not turn the status on, has
// none, only extends another, or no branch is named, no warden status is
// posted: nothing would ever replace it.
func TestNoWardenStatusWhereWardenPostsNone(t *testing.T) {
	for name, main := range map[string]string{
		"off": "status:\n  enabled: false\n", "extends": "extends: org/base\n", "none": "",
	} {
		t.Run(name, func(t *testing.T) {
			forge := &fakeForge{configs: map[string]string{}}
			if main != "" {
				forge.configs["main"] = main
			}
			if err := notice(t, &fakeChecks{}, forge).Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
				t.Fatal(err)
			}
			if len(forge.created) != 0 {
				t.Errorf("posted %v where warden posts no status", forge.created)
			}
		})
	}
	forge := &fakeForge{configs: map[string]string{"main": "status:\n  enabled: true\n"}}
	n := notice(t, &fakeChecks{}, forge)
	n.StatusFrom = ""
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if len(forge.created) != 0 {
		t.Errorf("posted %v with no trusted branch to read the config from", forge.created)
	}
}

// Every tick refuses again: a commit already told about the same refusal
// is not told again. A different refusal is news.
func TestACommitIsToldAboutARefusalOnce(t *testing.T) {
	checks := &fakeChecks{}
	forge := &fakeForge{configs: map[string]string{"main": "status:\n  enabled: true\n"}}
	n := notice(t, checks, forge)

	for range 3 {
		if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
			t.Fatal(err)
		}
	}
	if len(checks.completed) != 1 || len(forge.created) != 1 {
		t.Fatalf("told %d checks and %d statuses for one refusal, want one each", len(checks.completed), len(forge.created))
	}
	if err := n.Refused(t.Context(), "abc123", ports.RefusalGit); err != nil {
		t.Fatal(err)
	}
	if len(checks.completed) != 2 {
		t.Errorf("a different refusal was not told: %v", checks.completed)
	}
}

// A forge that fails leaves the commit untold, so the next tick tries
// again; the record still says the box refuses.
func TestAFailedTellingIsTriedAgain(t *testing.T) {
	checks := &fakeChecks{err: errors.New("github is down")}
	n := notice(t, checks, &fakeForge{})

	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err == nil {
		t.Fatal("a failed check reported success")
	}
	rec, ok, err := Read(n.Path)
	if err != nil || !ok {
		t.Fatalf("no record after a refusal: %v", err)
	}
	if len(rec.Told) != 0 {
		t.Errorf("recorded %v as told", rec.Told)
	}
	checks.err = nil
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if len(checks.completed) != 1 {
		t.Errorf("the second tick did not tell the commit: %v", checks.completed)
	}
}

// The record says what refuses and since when; it keeps its start across
// ticks, and MayRun ends it.
func TestTheRecordSaysSinceWhenAndEndsWhenTheBoxMayRun(t *testing.T) {
	n := notice(t, &fakeChecks{}, &fakeForge{})
	start := n.Now()
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	n.Now = func() time.Time { return start.Add(2 * time.Hour) }
	if err := n.Refused(t.Context(), "def456", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := Read(n.Path)
	if err != nil || !ok {
		t.Fatalf("Read: %v %v", ok, err)
	}
	if rec.Kind != "tools" || !rec.Since.Equal(start) {
		t.Errorf("record %+v, want tools since %s", rec, start)
	}
	if err := n.MayRun(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(n.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record outlived MayRun: %v", err)
	}
	if err := n.MayRun(); err != nil {
		t.Errorf("MayRun without a record: %v", err)
	}
}

// Without a forge (no token, no repository) the box still records its
// refusal for its operator's commands.
func TestWithoutAForgeTheRefusalIsStillRecorded(t *testing.T) {
	n := &Notice{Path: filepath.Join(t.TempDir(), "refusal.json"), Now: time.Now}
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := Read(n.Path); err != nil || !ok {
		t.Errorf("no record: %v %v", ok, err)
	}
}

// Boot's check covers the tools only: it ends a tools refusal, never
// another guard's.
func TestEndIfEndsOnlyARefusalOfItsKind(t *testing.T) {
	n := notice(t, &fakeChecks{}, &fakeForge{})
	if err := n.Note(ports.RefusalGit); err != nil {
		t.Fatal(err)
	}
	if err := EndIf(n.Path, ports.RefusalTools.Kind); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := Read(n.Path); !ok {
		t.Fatal("a tools check ended a git refusal")
	}
	if err := n.Note(ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if err := EndIf(n.Path, ports.RefusalTools.Kind); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := Read(n.Path); ok {
		t.Error("a tools check left a tools refusal")
	}
	if err := EndIf(n.Path, ports.RefusalTools.Kind); err != nil {
		t.Errorf("EndIf without a record: %v", err)
	}
}

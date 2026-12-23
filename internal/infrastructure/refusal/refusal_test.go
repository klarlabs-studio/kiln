package refusal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// fakeForge is the forge's statuses and the warden configs by ref.
type fakeForge struct {
	configs   map[string]string            // ref -> .warden.yaml
	statuses  map[string]map[string]string // sha -> context -> state
	created   []string
	createErr error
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
	state, ok := f.statuses[sha][statusContext]
	return state, ok, nil
}

func (f *fakeForge) CreateStatus(_ context.Context, sha, state, statusContext, description string) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.created = append(f.created, strings.Join([]string{sha, state, statusContext, description}, "|"))
	return nil
}

const wardenOn = "status:\n  enabled: true\n"

func notice(t *testing.T, checks *fakeChecks, forge *fakeForge) *Notice {
	t.Helper()
	now := time.Date(2026, 12, 22, 23, 17, 0, 0, time.UTC)
	path, err := PathFor(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := &Notice{Path: path, Now: func() time.Time { return now }, StatusFrom: "main"}
	if checks != nil {
		n.Checks = checks
	}
	if forge != nil {
		n.Forge = forge
	}
	return n
}

// commit is a refused commit whose own run publishes warden's status.
func commit(sha string) ports.RefusedCommit { return ports.RefusedCommit{SHA: sha, WardenStatus: true} }

// #351: kiln's prove check fails on the commit, with the reason in general
// terms: nothing from the guard's own message, which names local paths.
func TestARefusedCommitsProveCheckFailsWithTheGeneralReason(t *testing.T) {
	checks := &fakeChecks{}
	if err := notice(t, checks, &fakeForge{}).Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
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
		"the default context":  {wardenOn, "warden/gate"},
		"a context of its own": {"status:\n  enabled: true\n  context: gate/warden\n", "gate/warden"},
	} {
		t.Run(name, func(t *testing.T) {
			forge := &fakeForge{configs: map[string]string{"main": c.config}}
			n := notice(t, &fakeChecks{}, forge)
			for _, sha := range []string{"abc123", "def456"} {
				if err := n.Refused(t.Context(), commit(sha), ports.RefusalTools); err != nil {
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

// #354 review, point 5: a commit whose own run publishes no warden status
// (a fork's, or on Linux a confined one) gets no pending: nothing would
// ever replace it.
func TestNoPendingStatusForACommitWhoseRunPublishesNone(t *testing.T) {
	forge := &fakeForge{configs: map[string]string{"main": wardenOn}}
	n := notice(t, &fakeChecks{}, forge)
	if err := n.Refused(t.Context(), ports.RefusedCommit{SHA: "fork1"}, ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if len(forge.created) != 0 {
		t.Errorf("posted %v for a commit whose run publishes no status", forge.created)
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
		"the repository posts warden/gate": {wardenOn, []string{"fork1|pending|warden/gate|"}},
	} {
		t.Run(name, func(t *testing.T) {
			forge := &fakeForge{configs: map[string]string{"fork1": forks}}
			if c.main != "" {
				forge.configs["main"] = c.main
			}
			if err := notice(t, &fakeChecks{}, forge).Refused(t.Context(), commit("fork1"), ports.RefusalTools); err != nil {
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

// Never over a status that exists, whatever its state.
func TestAnExistingWardenStatusIsNeverOverwritten(t *testing.T) {
	for _, state := range []string{"success", "failure", "error", "pending"} {
		t.Run(state, func(t *testing.T) {
			forge := &fakeForge{
				configs:  map[string]string{"main": wardenOn},
				statuses: map[string]map[string]string{"abc123": {"warden/gate": state}},
			}
			if err := notice(t, &fakeChecks{}, forge).Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
				t.Fatal(err)
			}
			if len(forge.created) != 0 {
				t.Errorf("posted %v over an existing %s status", forge.created, state)
			}
		})
	}
}

// Where the watched branch's config does not turn the status on, has none,
// only extends another, or no branch is named, no warden status is posted.
func TestNoWardenStatusWhereWardenPostsNone(t *testing.T) {
	for name, main := range map[string]string{
		"off": "status:\n  enabled: false\n", "extends": "extends: org/base\n", "none": "",
	} {
		t.Run(name, func(t *testing.T) {
			forge := &fakeForge{configs: map[string]string{}}
			if main != "" {
				forge.configs["main"] = main
			}
			if err := notice(t, &fakeChecks{}, forge).Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
				t.Fatal(err)
			}
			if len(forge.created) != 0 {
				t.Errorf("posted %v where warden posts no status", forge.created)
			}
		})
	}
	forge := &fakeForge{configs: map[string]string{"main": wardenOn}}
	n := notice(t, &fakeChecks{}, forge)
	n.StatusFrom = ""
	if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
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
	forge := &fakeForge{configs: map[string]string{"main": wardenOn}}
	n := notice(t, checks, forge)
	for range 3 {
		if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
			t.Fatal(err)
		}
	}
	if len(checks.completed) != 1 || len(forge.created) != 1 {
		t.Fatalf("told %d checks and %d statuses for one refusal, want one each", len(checks.completed), len(forge.created))
	}
	if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalGit); err != nil {
		t.Fatal(err)
	}
	if len(checks.completed) != 2 {
		t.Errorf("a different refusal was not told: %v", checks.completed)
	}
}

// A check the forge refused leaves the commit's check untold, so the next
// tick tries again; the record still says the box refuses.
func TestAFailedCheckIsTriedAgain(t *testing.T) {
	checks := &fakeChecks{err: errors.New("github is down")}
	n := notice(t, checks, &fakeForge{})
	if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err == nil {
		t.Fatal("a failed check reported success")
	}
	rec, ok, err := Read(n.Path)
	if err != nil || !ok || len(rec.Checked) != 0 {
		t.Fatalf("record %+v (%v, %v), want the refusal and nothing told", rec, ok, err)
	}
	checks.err = nil
	if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if len(checks.completed) != 1 {
		t.Errorf("the second tick did not tell the commit: %v", checks.completed)
	}
}

// #354 review, point 6: the check and the status are told and remembered
// apart. A status the forge refuses does not post another failed check on
// every tick; it is asked again alone.
func TestACheckToldIsNotRepeatedForAStatusThatFailed(t *testing.T) {
	checks := &fakeChecks{}
	forge := &fakeForge{configs: map[string]string{"main": wardenOn}, createErr: errors.New("resource not accessible by integration")}
	n := notice(t, checks, forge)
	for range 3 {
		if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err == nil {
			t.Fatal("a failed status reported success")
		}
	}
	if len(checks.completed) != 1 {
		t.Errorf("posted %d failed checks for one refusal while the status failed, want 1", len(checks.completed))
	}
	forge.createErr = nil
	if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if len(forge.created) != 1 || len(checks.completed) != 1 {
		t.Errorf("after the forge recovered: %d statuses, %d checks; want 1 and 1", len(forge.created), len(checks.completed))
	}
}

// #354 review, point 7: a box that cannot post records the refusal but no
// commit as told, so once it has a token it tells them.
func TestWithoutAForgeNothingIsRecordedAsTold(t *testing.T) {
	n := notice(t, nil, nil)
	if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := Read(n.Path)
	if err != nil || !ok || len(rec.Checked) != 0 || len(rec.Pending) != 0 {
		t.Fatalf("record %+v (%v, %v), want the refusal with nothing told", rec, ok, err)
	}
	checks := &fakeChecks{}
	n.Checks = checks
	if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if len(checks.completed) != 1 {
		t.Errorf("a box that got its token did not tell the commit: %v", checks.completed)
	}
}

// #354 review, point 3: a record that cannot be read does not silence the
// refusal: it counts as none, and the commit is told.
func TestAnUnreadableRecordDoesNotSilenceTheRefusal(t *testing.T) {
	for name, body := range map[string]string{
		"corrupt":   "{not json",
		"too large": `{"kind":"tools","x":"` + strings.Repeat("a", maxRecord) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			checks := &fakeChecks{}
			n := notice(t, checks, &fakeForge{})
			if err := os.MkdirAll(filepath.Dir(n.Path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(n.Path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
				t.Fatalf("Refused: %v", err)
			}
			if len(checks.completed) != 1 {
				t.Errorf("told %v, want the commit told", checks.completed)
			}
		})
	}
}

// #354 review, point 2: what sits at the record's path is read as a
// regular file only. A pipe blocks nothing, a link is not followed, and a
// link is replaced, never written through or removed through.
func TestTheRecordIsReadAsARegularFileOnly(t *testing.T) {
	t.Run("a pipe", func(t *testing.T) {
		n := notice(t, &fakeChecks{}, &fakeForge{})
		if err := os.MkdirAll(filepath.Dir(n.Path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(n.Path, 0o600); err != nil {
			t.Skipf("mkfifo: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, _, err := Read(n.Path)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Error("read a pipe as a record")
			}
		case <-time.After(30 * time.Second):
			// A backstop, not a timing: a read of the pipe never returns.
			t.Fatal("reading the record blocked on a pipe")
		}
	})
	t.Run("a link", func(t *testing.T) {
		n := notice(t, &fakeChecks{}, &fakeForge{})
		if err := os.MkdirAll(filepath.Dir(n.Path), 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "elsewhere.json")
		if err := os.WriteFile(target, []byte(`{"kind":"tools"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, n.Path); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := Read(n.Path); err == nil || ok {
			t.Errorf("read through a link: ok %v, err %v", ok, err)
		}
		if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalGit); err != nil {
			t.Fatal(err)
		}
		if body, _ := os.ReadFile(target); string(body) != `{"kind":"tools"}` {
			t.Errorf("wrote through the link: %s", body)
		}
		if info, err := os.Lstat(n.Path); err != nil || !info.Mode().IsRegular() {
			t.Errorf("the link was not replaced by the record: %v %v", info, err)
		}
		if err := n.MayRun(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(target); err != nil {
			t.Errorf("removed through the link: %v", err)
		}
	})
}

// The record lives under the tool guard's state directory, in a directory
// of its own: the tool guard reads every *.json there as its own record.
func TestTheRecordIsKilnsNotTheClones(t *testing.T) {
	state, box := t.TempDir(), t.TempDir()
	path, err := PathFor(state, box)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != filepath.Join(state, Dir) || strings.HasSuffix(path, ".json") {
		t.Errorf("record at %s, want a non-json file under %s", path, filepath.Join(state, Dir))
	}
	if strings.HasPrefix(path, box) {
		t.Errorf("record at %s, inside the box's clone", path)
	}
	if other, _ := PathFor(state, t.TempDir()); other == path {
		t.Error("two boxes share a record")
	}
}

// The record says what refuses and since when; it keeps its start across
// ticks, and MayRun ends it.
func TestTheRecordSaysSinceWhenAndEndsWhenTheBoxMayRun(t *testing.T) {
	n := notice(t, &fakeChecks{}, &fakeForge{})
	start := n.Now()
	if err := n.Refused(t.Context(), commit("abc123"), ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	n.Now = func() time.Time { return start.Add(2 * time.Hour) }
	if err := n.Refused(t.Context(), commit("def456"), ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := Read(n.Path)
	if err != nil || !ok || rec.Kind != "tools" || !rec.Since.Equal(start) {
		t.Fatalf("record %+v (%v, %v), want tools since %s", rec, ok, err, start)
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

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

func notice(t *testing.T, checks *fakeChecks) *Notice {
	t.Helper()
	now := time.Date(2026, 12, 22, 23, 17, 0, 0, time.UTC)
	path, err := PathFor(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := &Notice{Path: path, Now: func() time.Time { return now }}
	if checks != nil {
		n.Checks = checks
	}
	return n
}

// #351: kiln's prove check fails on the commit, with the reason in general
// terms: nothing from the guard's own message, which names local paths.
func TestARefusedCommitsProveCheckFailsWithTheGeneralReason(t *testing.T) {
	checks := &fakeChecks{}
	if err := notice(t, checks).Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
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

// Every tick refuses again: a commit already told about the same refusal
// is not told again. A different refusal is news.
func TestACommitIsToldAboutARefusalOnce(t *testing.T) {
	checks := &fakeChecks{}
	n := notice(t, checks)
	for range 3 {
		if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
			t.Fatal(err)
		}
	}
	if len(checks.completed) != 1 {
		t.Fatalf("told %d checks for one refusal, want one", len(checks.completed))
	}
	if err := n.Refused(t.Context(), "abc123", ports.RefusalGit); err != nil {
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
	n := notice(t, checks)
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err == nil {
		t.Fatal("a failed check reported success")
	}
	rec, ok, err := Read(n.Path)
	if err != nil || !ok || len(rec.Checked) != 0 {
		t.Fatalf("record %+v (%v, %v), want the refusal and nothing told", rec, ok, err)
	}
	checks.err = nil
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	if len(checks.completed) != 1 {
		t.Errorf("the second tick did not tell the commit: %v", checks.completed)
	}
}

// #354 review, point 7: a box that cannot post records the refusal but no
// commit as told, so once it has a token it tells them.
func TestWithoutAForgeNothingIsRecordedAsTold(t *testing.T) {
	n := notice(t, nil)
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := Read(n.Path)
	if err != nil || !ok || len(rec.Checked) != 0 {
		t.Fatalf("record %+v (%v, %v), want the refusal with nothing told", rec, ok, err)
	}
	checks := &fakeChecks{}
	n.Checks = checks
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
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
			n := notice(t, checks)
			if err := os.MkdirAll(filepath.Dir(n.Path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(n.Path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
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
		n := notice(t, &fakeChecks{})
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
		n := notice(t, &fakeChecks{})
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
		if err := n.Refused(t.Context(), "abc123", ports.RefusalGit); err != nil {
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
	n := notice(t, &fakeChecks{})
	start := n.Now()
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err != nil {
		t.Fatal(err)
	}
	n.Now = func() time.Time { return start.Add(2 * time.Hour) }
	if err := n.Refused(t.Context(), "def456", ports.RefusalTools); err != nil {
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
	n := notice(t, &fakeChecks{})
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

// #354 second review, point 4: a record that cannot be saved (a full disk,
// a directory kiln cannot write) does not stop the telling: the commit is
// told, and the error comes back.
func TestARecordThatCannotBeSavedDoesNotStopTheTelling(t *testing.T) {
	checks := &fakeChecks{}
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n := &Notice{Checks: checks, Path: filepath.Join(blocked, Dir, "box.refusal")}
	if err := n.Refused(t.Context(), "abc123", ports.RefusalTools); err == nil {
		t.Error("a record that could not be saved reported success")
	}
	if len(checks.completed) != 1 {
		t.Errorf("told %v, want the commit told", checks.completed)
	}
}

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/toolguard"
)

// reportFixture is one box clone's PATH directory and its guard, sharing the
// state directory every record is written to.
type reportFixture struct {
	repo, bin string
	g         *toolguard.Guard
	w         ports.ToolWatch
}

func newReportFixture(t *testing.T, state string) *reportFixture {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	writeTool(t, filepath.Join(bin, "git"), "the operator's git")
	return &reportFixture{repo: t.TempDir(), bin: bin, g: &toolguard.Guard{StateDir: state, PATH: bin}}
}

func (f *reportFixture) watch(t *testing.T, runID string) {
	t.Helper()
	w, err := f.g.Watch(context.Background(), f.repo, runID, true)
	if err != nil {
		t.Fatalf("Watch %s: %v", f.repo, err)
	}
	f.w = w
}

func (f *reportFixture) finish(t *testing.T, o ports.RunOutcome) {
	t.Helper()
	if _, err := f.w.Finish(context.Background(), o); err != nil {
		t.Fatalf("Finish %s: %v", f.repo, err)
	}
}

func writeTool(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n# "+body+"\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
}

// relinkTool points the link at path to target, as an updater does.
func relinkTool(t *testing.T, target, path string) {
	t.Helper()
	time.Sleep(5 * time.Millisecond)
	if err := os.Symlink(target, path+".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

// editRecord rewrites the record of repo in state with edit.
func editRecord(t *testing.T, state, repo string, edit func(map[string]any)) {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(state, "*.json"))
	for _, p := range paths {
		raw, err := os.ReadFile(p) //nolint:gosec // test state
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if m["repo"] != repo {
			continue
		}
		edit(m)
		out, _ := json.Marshal(m)
		if err := os.WriteFile(p, out, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("no record for %s", repo)
}

// Every observation state and every backing value reaches the operator as
// its documented text, in the report and in its JSON (#313 re-review): the
// strings are written out here, not taken from the constants, so a stub
// left in place fails.
func TestToolsReportSaysEveryStateInWords(t *testing.T) {
	repoWith(t, "")
	t.Setenv("HOME", t.TempDir())
	state := t.TempDir()
	t.Setenv("KILN_TOOLGUARD_DIR", state)

	observed, notCompared, never, legacy := newReportFixture(t, state), newReportFixture(t, state), newReportFixture(t, state), newReportFixture(t, state)
	legacyObserved, accepted, looks := newReportFixture(t, state), newReportFixture(t, state), newReportFixture(t, state)
	matches, changed, gone, unknown := newReportFixture(t, state), newReportFixture(t, state), newReportFixture(t, state), newReportFixture(t, state)
	// The links whose recorded file is still there, or gone.
	for _, f := range []*reportFixture{matches, gone} {
		release := filepath.Join(filepath.Dir(f.bin), "releases", "1", "tool")
		writeTool(t, release, "release 1")
		if err := os.Symlink(release, filepath.Join(f.bin, "tool")); err != nil {
			t.Fatal(err)
		}
	}

	// Every watch first: a watch refuses once any record shows a change.
	observed.watch(t, "run-observed")
	notCompared.notComparedWatch(t)
	never.watch(t, "run-never")
	legacy.watch(t, "")
	legacyObserved.watch(t, "")
	accepted.watch(t, "run-accepted")
	looks.watch(t, "")
	for _, f := range []*reportFixture{matches, changed, gone, unknown} {
		f.watch(t, "run-backing")
	}
	for _, f := range []*reportFixture{legacyObserved, looks, matches, changed, gone, unknown} {
		f.finish(t, ports.OutcomeSucceeded)
	}

	writeTool(t, filepath.Join(observed.bin, "docker"), "new") // no recorded file
	observed.finish(t, ports.OutcomeOversubscribed)

	writeTool(t, filepath.Join(notCompared.bin, "docker"), "new")
	if err := os.Chmod(notCompared.bin, 0); err != nil {
		t.Fatal(err)
	}
	_, ferr := notCompared.w.Finish(context.Background(), ports.OutcomeFailed)
	if err := os.Chmod(notCompared.bin, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if ferr == nil {
		t.Fatal("the unreadable directory was compared")
	}

	writeTool(t, filepath.Join(never.bin, "docker"), "new")
	writeTool(t, filepath.Join(legacy.bin, "docker"), "new")
	writeTool(t, filepath.Join(legacyObserved.bin, "docker"), "new")

	writeTool(t, filepath.Join(accepted.bin, "docker"), "an upgrade")
	accepted.finish(t, ports.OutcomeFailed)
	if _, err := accepted.g.Ack(context.Background(), accepted.repo); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	writeTool(t, filepath.Join(accepted.bin, "kubectl"), "after the acceptance")

	editRecord(t, state, looks.repo, func(m map[string]any) { m["finished"] = m["started"] })
	writeTool(t, filepath.Join(looks.bin, "docker"), "new")

	next := filepath.Join(filepath.Dir(matches.bin), "releases", "2", "tool")
	writeTool(t, next, "release 2")
	relinkTool(t, next, filepath.Join(matches.bin, "tool"))

	time.Sleep(5 * time.Millisecond)
	writeTool(t, filepath.Join(changed.bin, "git"), "rewritten in place")

	next = filepath.Join(filepath.Dir(gone.bin), "releases", "2", "tool")
	writeTool(t, next, "release 2")
	relinkTool(t, next, filepath.Join(gone.bin, "tool"))
	if err := os.RemoveAll(filepath.Join(filepath.Dir(gone.bin), "releases", "1")); err != nil {
		t.Fatal(err)
	}

	git := filepath.Join(unknown.bin, "git")
	editRecord(t, state, unknown.repo, func(m map[string]any) {
		files := m["files"].(map[string]any)
		self := files[git].(map[string]any)["self"].(map[string]any)
		delete(self, "ino")
	})
	writeTool(t, git, "rewritten")

	observations := []string{
		"observed to the run's end",
		"the run ended, but its end could not be compared",
		"never observed to the run's end",
		"a legacy record: which run took it, and how it ended, are unknown",
		"a baseline the operator accepted, not a run observed",
		"looks like a baseline the operator accepted",
	}
	backings := []string{"still as recorded", "not as recorded", "gone", "unknown: the record does not pin that file"}

	out, errOut, code := capture(t, "box", "tools-report", "--all")
	if code != ExitOK {
		t.Fatalf("tools-report: exit %d: %s", code, errOut)
	}
	for _, want := range append(append([]string{"new since the record"}, observations...), backings...) {
		if !strings.Contains(out, want) {
			t.Errorf("the report never says %q:\n%s", want, out)
		}
	}

	jsonOut, _, code := capture(t, "box", "tools-report", "--all", "--json")
	var reports []toolguard.Report
	if code != ExitOK || json.Unmarshal([]byte(jsonOut), &reports) != nil {
		t.Fatalf("tools-report --json: exit %d: %s", code, jsonOut)
	}
	seen := map[string]bool{}
	for _, r := range reports {
		seen[string(r.Observation)] = true
		for _, p := range r.Refused {
			seen["backing:"+string(p.Backing)] = true
			if p.New && p.Backing == "" {
				seen["backing:none"] = true
			}
		}
	}
	for _, want := range observations {
		if !seen[want] {
			t.Errorf("--json has no observation %q", want)
		}
	}
	for _, want := range append(backings, "none") {
		if !seen["backing:"+want] {
			t.Errorf("--json has no backing %q", want)
		}
	}
}

// notComparedWatch watches with a run that is not kept after a clean
// finish, as a same-repo run is: its record stays only when the end could
// not be compared.
func (f *reportFixture) notComparedWatch(t *testing.T) {
	t.Helper()
	w, err := f.g.Watch(context.Background(), f.repo, "run-not-compared", false)
	if err != nil {
		t.Fatal(err)
	}
	f.w = w
}

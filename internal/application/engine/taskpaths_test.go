package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// history is what git says each commit changed since an earlier one: by
// "base..head", the paths, or an error when it can't tell.
type history struct {
	changed map[string][]string
	errs    map[string]error
	asked   []string
}

func (h *history) Since(_ context.Context, _, base, head string) ([]string, error) {
	h.asked = append(h.asked, base+".."+head)
	if err := h.errs[base+".."+head]; err != nil {
		return nil, err
	}
	paths, ok := h.changed[base+".."+head]
	if !ok {
		return nil, errors.New("history: not asked for in this test")
	}
	return paths, nil
}

// countingTasks runs each task, failing those named in fail.
type countingTasks struct {
	scriptedTasks
	ran  []string
	fail map[string]bool
}

func (c *countingTasks) Run(_ context.Context, req ports.TaskRequest) ports.TaskResult {
	c.ran = append(c.ran, req.Name)
	if c.fail[req.Name] {
		return ports.TaskResult{Name: req.Name, Err: errors.New("task failed")}
	}
	return ports.TaskResult{Name: req.Name}
}

const dbPlan = `
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
  tag: [prove]
prove: {from: warden}
tasks:
  db: {on: [push, tag], run: make db-test, paths: ["db/**"]}
`

type pathsBox struct {
	h     *harness
	tasks *countingTasks
	git   *history
	plan  config.Pipeline
}

func newPathsBox(t *testing.T) *pathsBox {
	t.Helper()
	h := newHarness(t)
	b := &pathsBox{h: h, tasks: &countingTasks{fail: map[string]bool{}},
		git: &history{changed: map[string][]string{}, errs: map[string]error{}}}
	h.engine.Tasks, h.engine.Worktrees, h.engine.Changes = b.tasks, inPlace{}, b.git
	p, err := config.Parse(strings.NewReader(dbPlan))
	if err != nil {
		t.Fatal(err)
	}
	b.plan = p
	return b
}

// build runs commit, pushed to ref, and returns the db task's record.
func (b *pathsBox) build(t *testing.T, commit, ref string) run.Task {
	t.Helper()
	r := Request{SHA: commit, Event: isolation.EventPush, Ref: ref, Repo: "klarlabs-studio/kiln", Dir: t.TempDir(), Pipeline: b.plan}
	got, _ := b.h.engine.Execute(t.Context(), r)
	if got == nil || len(got.Tasks) != 1 {
		t.Fatalf("run of %s: %+v", commit, got)
	}
	return got.Tasks[0]
}

func (b *pathsBox) ranLast(name string) bool {
	return len(b.tasks.ran) > 0 && b.tasks.ran[len(b.tasks.ran)-1] == name
}

const (
	c1 = "1111111111111111111111111111111111111111"
	c2 = "2222222222222222222222222222222222222222"
	c3 = "3333333333333333333333333333333333333333"
	c4 = "4444444444444444444444444444444444444444"
)

const main = "refs/heads/main"

// #400: with no earlier pass of the task on the ref, it runs, and says why.
func TestAPathsTaskWithNoEarlierPassRuns(t *testing.T) {
	b := newPathsBox(t)
	got := b.build(t, c1, main)
	if !got.OK || got.Skipped || !strings.Contains(got.Why, "no earlier pass") {
		t.Errorf("task = %+v, want it run, saying there is no earlier pass", got)
	}
}

// A change outside the paths since the last pass skips the task and says
// so, naming the commit it compared with; one inside runs it.
func TestAPathsTaskRunsOnlyWhenItsPathsChanged(t *testing.T) {
	b := newPathsBox(t)
	b.build(t, c1, main)

	b.git.changed[c1+".."+c2] = []string{"docs/readme.md"}
	got := b.build(t, c2, main)
	if !got.Skipped || got.OK || got.Base != c1 || !strings.Contains(got.Why, run.ShortSHA(c1)) {
		t.Errorf("docs only: task = %+v, want skipped against %s", got, run.ShortSHA(c1))
	}
	if c, _ := b.h.checks.Conclusions(ports.TaskName("db")); c != ports.ConclusionSkipped {
		t.Errorf("check = %s, want skipped", c)
	}

	b.tasks.ran = nil
	b.git.changed[c1+".."+c3] = []string{"docs/readme.md", "db/migrations/002.sql"}
	got = b.build(t, c3, main)
	if got.Skipped || !got.OK || !b.ranLast("db") {
		t.Errorf("db changed: task = %+v, ran %v", got, b.tasks.ran)
	}
}

// The case the base rule exists for: build 1 changes db/ and the task
// fails; build 2 changes only docs. Against build 1 nothing in db/ changed,
// but the task never passed there: the base is the last pass, before build
// 1, so the task runs and the ref doesn't look green.
func TestAFailedRunIsNoBase(t *testing.T) {
	b := newPathsBox(t)
	b.build(t, c1, main) // passes: the base

	b.git.changed[c1+".."+c2] = []string{"db/schema.sql"}
	b.tasks.fail["db"] = true
	if got := b.build(t, c2, main); got.OK {
		t.Fatalf("build 1 = %+v, want the task failed", got)
	}

	b.tasks.fail["db"] = false
	b.tasks.ran = nil
	b.git.changed[c2+".."+c3] = []string{"docs/readme.md"}
	b.git.changed[c1+".."+c3] = []string{"db/schema.sql", "docs/readme.md"}
	got := b.build(t, c3, main)
	if got.Skipped || !b.ranLast("db") || got.Base != c1 {
		t.Errorf("task = %+v, ran %v: want it run against %s, the last pass", got, b.tasks.ran, run.ShortSHA(c1))
	}
}

// A skip never moves the base: two docs-only builds after a pass both
// compare with that pass.
func TestASkipCarriesTheBaseOn(t *testing.T) {
	b := newPathsBox(t)
	b.build(t, c1, main)
	b.git.changed[c1+".."+c2] = []string{"docs/a.md"}
	b.git.changed[c1+".."+c3] = []string{"docs/a.md", "docs/b.md"}
	b.build(t, c2, main)
	got := b.build(t, c3, main)
	if !got.Skipped || got.Base != c1 {
		t.Errorf("task = %+v, want skipped against %s", got, run.ShortSHA(c1))
	}
	if slices.Contains(b.git.asked, c2+".."+c3) {
		t.Errorf("compared with the skipped build %s: %v", run.ShortSHA(c2), b.git.asked)
	}
}

// A pass of another definition of the task, on another ref or of another
// repository is no base.
func TestOnlyAPassOfThisDefinitionOnThisRefIsABase(t *testing.T) {
	b := newPathsBox(t)
	b.build(t, c1, "refs/heads/other")
	got := b.build(t, c2, main)
	if got.Skipped || !strings.Contains(got.Why, "no earlier pass") {
		t.Errorf("after a pass on another ref: %+v", got)
	}

	other := Request{SHA: c4, Event: isolation.EventPush, Ref: "refs/heads/elsewhere",
		Repo: "klarlabs-studio/other", Dir: t.TempDir(), Pipeline: b.plan}
	if _, err := b.h.engine.Execute(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	b.git.changed[c4+".."+c1] = []string{"docs/a.md"}
	elsewhere := b.build(t, c1, "refs/heads/elsewhere")
	if elsewhere.Skipped {
		t.Errorf("a pass of another repository's task was taken as the base: %+v", elsewhere)
	}

	b.plan.Tasks["db"] = config.Task{On: []string{"push", "tag"}, Run: "make db-test-v2", Paths: []string{"db/**"}}
	b.git.changed[c2+".."+c3] = []string{"docs/a.md"}
	got = b.build(t, c3, main)
	if got.Skipped || !strings.Contains(got.Why, "no earlier pass") {
		t.Errorf("after the task's definition changed: %+v", got)
	}
}

// Whenever git can't tell what changed — the base is no ancestor (a
// rewritten branch), a shallow history, a missing object — the task runs,
// and says why.
func TestAPathsTaskRunsWhenTheChangeCannotBeTold(t *testing.T) {
	b := newPathsBox(t)
	b.build(t, c1, main)
	b.git.errs[c1+".."+c2] = errors.New("c1 is not an ancestor of c2")
	got := b.build(t, c2, main)
	if got.Skipped || !b.ranLast("db") || !strings.Contains(got.Why, "not an ancestor") {
		t.Errorf("task = %+v, want it run, saying why", got)
	}
}

// A tag or a schedule runs every task, whatever changed, and git is not
// asked. (A tag's run needs its release checked first, so its task phase
// is asked directly.)
func TestATagOrAScheduleRunsAPathsTaskAlways(t *testing.T) {
	b := newPathsBox(t)
	b.build(t, c1, main) // a pass, so only the event decides
	nt := config.NamedTask{Name: "db", Task: b.plan.Tasks["db"]}
	for _, event := range []isolation.Event{isolation.EventTag, isolation.Event("schedule")} {
		r := Request{SHA: c2, Event: event, Ref: main, Repo: "klarlabs-studio/kiln", Pipeline: b.plan}
		got := b.h.engine.taskPaths(t.Context(), r, nt, t.TempDir())
		if got.skip || !strings.Contains(got.why, "runs every task") {
			t.Errorf("%s: %+v, want it run", event, got)
		}
	}
	if len(b.git.asked) != 0 {
		t.Errorf("asked git %v", b.git.asked)
	}
}

// A box with no way to ask git runs every task.
func TestWithoutGitAPathsTaskRuns(t *testing.T) {
	b := newPathsBox(t)
	b.h.engine.Changes = nil
	b.build(t, c1, main)
	got := b.build(t, c4, main)
	if got.Skipped {
		t.Errorf("task = %+v, want it run", got)
	}
}

// A record from before paths has no definition, and nothing with an empty
// definition is ever a base: such a pass is no proof of this task.
func TestARecordWithoutADefinitionIsNoBase(t *testing.T) {
	b := newPathsBox(t)
	old := run.New(c1, main, "push", false, "klarlabs-studio/kiln")
	old.Tasks = []run.Task{{Name: "db", OK: true}}
	old.Succeed()
	if err := b.h.store.Save(old); err != nil {
		t.Fatal(err)
	}
	if base, err := lastPass(b.h.store, "klarlabs-studio/kiln", main, "db", ""); err != nil || base != "" {
		t.Fatalf("lastPass with no definition = %q, %v; want none", base, err)
	}
	b.git.changed[c1+".."+c2] = []string{"docs/a.md"}
	got := b.build(t, c2, main)
	if got.Skipped || !strings.Contains(got.Why, "no earlier pass") {
		t.Errorf("task = %+v, want it run: an old record is no base", got)
	}
}

// What else changes what a task runs is part of its definition: a task
// reaches the plan's services by name, so a pass from before a service's
// new version is no base.
func TestAPassBeforeTheServicesChangedIsNoBase(t *testing.T) {
	b := newPathsBox(t)
	b.plan.Services = map[string]config.Service{"db": {Image: "postgres:16"}}
	b.build(t, c1, main)
	b.plan.Services = map[string]config.Service{"db": {Image: "postgres:17"}}
	b.git.changed[c1+".."+c2] = []string{"docs/a.md"}
	got := b.build(t, c2, main)
	if got.Skipped || !strings.Contains(got.Why, "no earlier pass") {
		t.Errorf("task = %+v, want it run after the services changed", got)
	}
}

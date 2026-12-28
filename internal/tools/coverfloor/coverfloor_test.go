package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The floors are the repository's own: read from .coverctl.yaml, the file
// CI's coverctl reads, so the gate and CI cannot hold different numbers.
func TestFloorsAreReadFromCoverctlConfig(t *testing.T) {
	floors, err := loadFloors(filepath.Join("..", "..", "..", ".coverctl.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]floor{}
	for _, f := range floors {
		byName[f.Name] = f
	}
	mcp, ok := byName["mcpsrv"]
	if !ok || mcp.Min != 75 || mcp.Dir != "internal/interfaces/mcpsrv" {
		t.Errorf("mcpsrv floor = %+v", mcp)
	}
	if len(floors) < 20 {
		t.Errorf("%d floors read, want every domain", len(floors))
	}
}

// Only the floors a push touches are measured. A change to the floors
// themselves, or to the module's dependencies, measures all of them.
func TestTouchedFloors(t *testing.T) {
	floors := []floor{
		{Name: "engine", Dir: "internal/application/engine", Min: 83},
		{Name: "mcpsrv", Dir: "internal/interfaces/mcpsrv", Min: 75},
	}
	for name, c := range map[string]struct {
		changed []string
		want    []string
	}{
		"docs only":          {[]string{"README.md", "docs/operating.md"}, nil},
		"a package's code":   {[]string{"internal/interfaces/mcpsrv/commands.go"}, []string{"mcpsrv"}},
		"a test only":        {[]string{"internal/application/engine/x_test.go"}, []string{"engine"}},
		"a subpackage":       {[]string{"internal/application/engine/sub/y.go"}, []string{"engine"}},
		"a sibling prefix":   {[]string{"internal/interfaces/mcpsrvx/z.go"}, nil},
		"an unfloored pkg":   {[]string{"internal/interfaces/cli/status.go"}, nil},
		"testdata":           {[]string{"internal/interfaces/mcpsrv/testdata/fixture.go"}, nil},
		"the floors":         {[]string{".coverctl.yaml"}, []string{"engine", "mcpsrv"}},
		"the dependencies":   {[]string{"go.sum"}, []string{"engine", "mcpsrv"}},
		"go.mod":             {[]string{"go.mod"}, []string{"engine", "mcpsrv"}},
		"nothing":            {nil, nil},
		"blank lines around": {[]string{"", "internal/interfaces/mcpsrv/a.go", ""}, []string{"mcpsrv"}},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for _, f := range touched(floors, c.changed) {
				got = append(got, f.Name)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("touched = %q, want %q", got, c.want)
			}
		})
	}
}

// A block several test binaries report counts once, covered if any of them
// ran it: with -coverpkg every test binary reports every block.
func TestCoverageMergesBlocksAcrossTestBinaries(t *testing.T) {
	profile := `mode: set
go.klarlabs.de/kiln/internal/a/a.go:1.1,2.2 3 1
go.klarlabs.de/kiln/internal/a/a.go:3.1,4.2 1 0
go.klarlabs.de/kiln/internal/a/sub/s.go:1.1,2.2 4 1
go.klarlabs.de/kiln/internal/b/b.go:1.1,2.2 5 1
go.klarlabs.de/kiln/internal/a/a.go:1.1,2.2 3 0
go.klarlabs.de/kiln/internal/a/a.go:3.1,4.2 1 0
go.klarlabs.de/kiln/internal/a/sub/s.go:1.1,2.2 4 0
`
	got, err := measure(strings.NewReader(profile), "go.klarlabs.de/kiln",
		[]floor{{Name: "a", Dir: "internal/a"}, {Name: "b", Dir: "internal/b"}, {Name: "c", Dir: "internal/c"}})
	if err != nil {
		t.Fatal(err)
	}
	// a: 3+4 of 3+1+4 statements.
	if got["a"].Covered != 7 || got["a"].Statements != 8 {
		t.Errorf("a = %+v, want 7 of 8", got["a"])
	}
	if got["b"].Covered != 5 || got["b"].Statements != 5 {
		t.Errorf("b = %+v", got["b"])
	}
	if _, ok := got["c"]; ok {
		t.Errorf("c has no blocks, yet = %+v", got["c"])
	}
}

func TestAMalformedProfileIsAnError(t *testing.T) {
	for _, p := range []string{"", "mode: set\nnot a block\n", "mode: set\nx.go:1.1,2.2 three 1\n",
		"mode: set\nnoposition 1 1\n"} {
		if _, err := measure(strings.NewReader(p), "m", nil); err == nil {
			t.Errorf("profile %q accepted", p)
		}
	}
}

// The verdict names each floor measured, its figure and its minimum, and
// fails on any floor below its minimum or with nothing measured.
func TestVerdict(t *testing.T) {
	floors := []floor{{Name: "a", Min: 75}, {Name: "b", Min: 80}, {Name: "c", Min: 50}}
	got := map[string]figure{"a": {Covered: 742, Statements: 1000}, "b": {Covered: 9, Statements: 10}}
	lines, ok := verdict(floors, got)
	if ok {
		t.Error("a floor below its minimum passed")
	}
	want := []string{
		"a  74.2% < 75% FAIL",
		"b  90.0% ≥ 80% ok",
		"c  no statements measured FAIL",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("lines:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if _, ok := verdict(floors[:2], map[string]figure{"a": {75, 100}, "b": {80, 100}}); !ok {
		t.Error("floors exactly met failed")
	}
}

// The tests that can run a floored package's code are its own and those of
// every package that imports it, directly or through its tests.
func TestPackagesThatReachAFloor(t *testing.T) {
	list := `go.klarlabs.de/kiln/internal/a
go.klarlabs.de/kiln/internal/a.test|go.klarlabs.de/kiln/internal/a [go.klarlabs.de/kiln/internal/a.test]
go.klarlabs.de/kiln/internal/b|go.klarlabs.de/kiln/internal/a
go.klarlabs.de/kiln/internal/b.test|go.klarlabs.de/kiln/internal/b [go.klarlabs.de/kiln/internal/b.test]|go.klarlabs.de/kiln/internal/a
go.klarlabs.de/kiln/internal/c
go.klarlabs.de/kiln/internal/c.test|go.klarlabs.de/kiln/internal/c|go.klarlabs.de/kiln/internal/z
go.klarlabs.de/kiln/internal/d.test|go.klarlabs.de/kiln/internal/d|go.klarlabs.de/kiln/internal/a/sub
go.klarlabs.de/kiln/internal/ab.test|go.klarlabs.de/kiln/internal/ab
`
	got := reaching(strings.NewReader(list), "go.klarlabs.de/kiln", []floor{{Name: "a", Dir: "internal/a"}})
	want := []string{"./internal/a", "./internal/b", "./internal/d"}
	if !slices.Equal(got, want) {
		t.Errorf("reaching = %q, want %q", got, want)
	}
}

// Outside the gate there is no change set: refuse rather than pass a push
// nothing was measured for. A push that touches no floored package passes
// at once, and says so.
func TestRunNeedsTheGatesChangeSet(t *testing.T) {
	t.Chdir(filepath.Join("..", "..", ".."))
	var out, errOut strings.Builder

	t.Setenv("WARDEN_CHANGED_FILES", "README.md\ndocs/operating.md")
	if code := run(&out, &errOut); code != 0 || out.String() != "coverfloor: the push touches no floored package\n" {
		t.Errorf("docs only: exit %d, out %q, err %q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if err := os.Unsetenv("WARDEN_CHANGED_FILES"); err != nil {
		t.Fatal(err)
	}
	if code := run(&out, &errOut); code != 2 ||
		errOut.String() != "coverfloor: WARDEN_CHANGED_FILES is not set: run it from the warden gate\n" {
		t.Errorf("unset: exit %d, err %q", code, errOut.String())
	}
}

func TestRunWithoutTheFloorsFails(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("WARDEN_CHANGED_FILES", "internal/interfaces/mcpsrv/a.go")
	var out, errOut strings.Builder
	if code := run(&out, &errOut); code != 2 || !strings.Contains(errOut.String(), ".coverctl.yaml") {
		t.Errorf("exit %d, err %q", code, errOut.String())
	}
}

// module writes a throwaway Go module with a floor on package a, whose test
// passes or fails, and makes it the working directory.
func module(t *testing.T, testBody string) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":         "module example.test/m\n\ngo 1.26\n",
		".coverctl.yaml": "version: 1\npolicy:\n  domains:\n    - name: a\n      match: [\"./a\", \"./a/...\"]\n      min: 50\n",
		"a/a.go":         "package a\n\nfunc Double(n int) int { return 2 * n }\n",
		"a/a_test.go":    "package a\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n" + testBody + "}\n",
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	t.Setenv("GOFLAGS", "-mod=mod")
}

// A measurement whose tests fail says why itself: the test step is a
// separate run, and a test that fails here (under load, say) and passes
// there would otherwise leave nothing to read (#318 review).
func TestAFailedMeasurementShowsTheTestOutput(t *testing.T) {
	module(t, "\tif Double(2) != 5 {\n\t\tt.Errorf(\"the measured test failed: Double(2) = %d\", Double(2))\n\t}\n")
	t.Setenv("WARDEN_CHANGED_FILES", "a/a.go")
	var out, errOut strings.Builder
	code := run(&out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, errOut.String())
	}
	for _, want := range []string{
		"--- FAIL: TestDouble",
		"the measured test failed: Double(2) = 4",
		"coverfloor: the tests that measure a failed",
	} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("the failure does not show %q:\n%s", want, errOut.String())
		}
	}
}

// End to end on a module of its own: the floor touched is measured and
// holds.
func TestAMeasuredFloorHolds(t *testing.T) {
	module(t, "\tif Double(2) != 4 {\n\t\tt.Error(\"wrong\")\n\t}\n")
	t.Setenv("WARDEN_CHANGED_FILES", "a/a.go")
	var out, errOut strings.Builder
	if code := run(&out, &errOut); code != 0 || out.String() != "a  100.0% ≥ 50% ok\n" {
		t.Errorf("exit %d, out %q, err %q", code, out.String(), errOut.String())
	}
}

// The gate of a commit already on its branch (a box gating main) can hand
// the step an empty change set: it measures nothing, says so, and passes;
// CI still enforces the floors.
func TestAnEmptyChangeSetMeasuresNothingAndSaysSo(t *testing.T) {
	t.Chdir(filepath.Join("..", "..", ".."))
	t.Setenv("WARDEN_CHANGED_FILES", "")
	var out, errOut strings.Builder
	if code := run(&out, &errOut); code != 0 ||
		out.String() != "coverfloor: the change set is empty: nothing measured (CI enforces the floors)\n" {
		t.Errorf("exit %d, out %q, err %q", code, out.String(), errOut.String())
	}
}

// A long failure keeps its end, where go test's verdict is, cut at a line
// start and marked.
func TestTailKeepsTheEndOfALongOutput(t *testing.T) {
	if got := string(tail([]byte("short\n"), 64)); got != "short\n" {
		t.Errorf("short output = %q", got)
	}
	got := string(tail([]byte("first line\nsecond line\nFAIL\tpkg\n"), 15))
	if got != "[earlier output cut]\nFAIL\tpkg\n" {
		t.Errorf("tail = %q", got)
	}
}

// The measurement's go test has a hang guard, not go's default ten minutes:
// that is wall clock, and a gate on a loaded machine ran into it while every
// test passed (PR 2's gate, 2026-12-24). Sixty minutes stops a hang, not a
// slow machine, as lint's and test's limits do (.warden.yaml).
func TestTheMeasurementHasAHangGuard(t *testing.T) {
	args := testArgs([]string{"./internal/boot/..."}, "/tmp/p.out", []string{"./internal/boot"})
	if !slices.Contains(args, "-timeout=60m") {
		t.Errorf("go %v: want -timeout=60m", args)
	}
	if args[0] != "test" || !slices.Contains(args, "-coverpkg=./internal/boot/...") || args[len(args)-1] != "./internal/boot" {
		t.Errorf("go %v: the measurement changed", args)
	}
}

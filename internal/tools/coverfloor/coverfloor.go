// Command coverfloor checks, at the pre-push gate, the coverage floors CI
// enforces (.coverctl.yaml, #316), for the floored packages a push touches.
//
// CI measures each floor with -coverpkg over every package's tests, so a
// package's figure counts what any test reaches. coverfloor measures the
// floors a push touches the same way: it runs the tests of every package
// that imports one (directly or from its tests) with -coverpkg set to those
// floors, merges the blocks the way a -coverpkg profile needs, and compares
// each with its minimum. On the same tree and the same OS that is CI's
// figure for those floors.
//
// It narrows the gap between the gate and CI; it does not close it:
//   - a floor is measured only when the push changes a Go file in it (or
//     .coverctl.yaml, go.mod, go.sum). A change elsewhere that lowers it,
//     such as deleting the CLI test that is what covers mcpsrv, is not
//     measured here; CI catches it.
//   - CI measures on Linux. Build-tagged files (_linux.go, _darwin.go) make
//     a floor's figure on macOS differ from CI's, either way.
//
// The changed paths come from warden (WARDEN_CHANGED_FILES, one per line);
// without the variable it refuses, rather than pass a push nothing was
// measured for. An empty change set (the gate of a commit already on its
// branch, such as a box gating main) measures nothing, says so, and passes:
// CI still enforces the floors. A push that touches no floored package exits
// at once.
//
// With -all-tests it is the gate's test step too (#386): it runs every
// package's tests with -race, as that step did, adding -coverpkg over the
// floors the push touches, and measures them from that one run, so the
// suite runs once instead of twice. A test that fails or hangs fails it, as
// before; nothing changes which tests run.
//
// It is in this repository, not coverctl, so a box's gate needs no new tool
// on PATH (the tool guard watches every binary a gate runs). It reads
// WARDEN_CHANGED_FILES, so it is commit-scoped for warden (ADR 0010 §5: and
// `go run` is opaque); it must never be declared tree_safe.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// floor is one .coverctl.yaml domain: a package subtree and its minimum.
type floor struct {
	Name string
	Dir  string // slash-separated, relative to the module root
	Min  float64
}

// figure is a floor's measured statements.
type figure struct {
	Covered, Statements int
}

func (f figure) percent() float64 {
	return 100 * float64(f.Covered) / float64(f.Statements)
}

// everything are the files whose change can move every floor.
var everything = []string{".coverctl.yaml", "go.mod", "go.sum"}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("coverfloor", flag.ContinueOnError)
	fs.SetOutput(errOut)
	allTests := fs.Bool("all-tests", false,
		"run every package's tests with -race, as the gate's test step, and take the floors from that one run (#386)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// "all-tests" without its dash would otherwise measure floors only, and
	// an untouched push would pass with no test run.
	if fs.NArg() > 0 {
		return say(errOut, 2, "unexpected argument %q", fs.Arg(0))
	}
	floors, err := loadFloors(".coverctl.yaml")
	if err != nil {
		return say(errOut, 2, "%v", err)
	}
	changed, set := os.LookupEnv("WARDEN_CHANGED_FILES")
	if !set {
		return say(errOut, 2, "WARDEN_CHANGED_FILES is not set: run it from the warden gate")
	}
	if *allTests {
		return suite(touched(floors, strings.Split(changed, "\n")), out, errOut)
	}
	if strings.TrimSpace(changed) == "" {
		// The gate of a commit already on its branch: warden measures from
		// the merge base with it, which is the commit itself.
		return say(out, 0, "the change set is empty: nothing measured (CI enforces the floors)")
	}
	check := touched(floors, strings.Split(changed, "\n"))
	if len(check) == 0 {
		return say(out, 0, "the push touches no floored package")
	}
	module, err := goOutput("list", "-m")
	if err != nil {
		return say(errOut, 2, "%v", err)
	}
	module = strings.TrimSpace(module)
	list, err := goOutput("list", "-test", "-f", "{{.ImportPath}}{{range .Deps}}|{{.}}{{end}}", "./...")
	if err != nil {
		return say(errOut, 2, "%v", err)
	}
	pkgs := reaching(strings.NewReader(list), module, check)
	profile, err := os.CreateTemp("", "coverfloor-*.out")
	if err != nil {
		return say(errOut, 2, "%v", err)
	}
	if err := profile.Close(); err != nil {
		return say(errOut, 2, "%v", err)
	}
	defer func() { _ = os.Remove(profile.Name()) }()

	var coverpkg []string
	for _, f := range check {
		coverpkg = append(coverpkg, "./"+f.Dir+"/...")
	}
	cmd := exec.Command("go", testArgs(coverpkg, profile.Name(), pkgs)...)
	var testOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &testOut, &testOut
	if err := cmd.Run(); err != nil {
		// The test step is a separate run: a test that fails here and
		// passes there must still say why, so the output is shown.
		_, _ = errOut.Write(tail(testOut.Bytes(), maxTestOutput))
		return say(errOut, 1, "the tests that measure %s failed (%v); their output is above", names(check), err)
	}
	return judge(check, module, profile.Name(), out, errOut)
}

// suite runs every package's tests once, as the gate's test step: with
// -race, and with -coverpkg over the floors in check when there are any,
// whose figures it then compares with their minimums. The tests' output
// goes to out and errOut as it comes, as the test step's did.
func suite(check []floor, out, errOut io.Writer) int {
	profile := ""
	if len(check) > 0 {
		f, err := os.CreateTemp("", "coverfloor-*.out")
		if err != nil {
			return say(errOut, 2, "%v", err)
		}
		if err := f.Close(); err != nil {
			return say(errOut, 2, "%v", err)
		}
		defer func() { _ = os.Remove(f.Name()) }()
		profile = f.Name()
	}
	cmd := exec.Command("go", suiteArgs(check, profile)...)
	cmd.Stdout, cmd.Stderr = out, errOut
	if err := cmd.Run(); err != nil {
		return say(errOut, 1, "the tests failed (%v); their output is above", err)
	}
	if len(check) == 0 {
		return say(out, 0, "the push touches no floored package: tests only, no floor measured")
	}
	module, err := goOutput("list", "-m")
	if err != nil {
		return say(errOut, 2, "%v", err)
	}
	return judge(check, strings.TrimSpace(module), profile, out, errOut)
}

// judge measures the floors in check from the profile and prints a line for
// each. A profile it cannot read or parse fails: nothing was measured.
func judge(check []floor, module, profile string, out, errOut io.Writer) int {
	raw, err := os.ReadFile(profile)
	if err != nil {
		return say(errOut, 2, "%v", err)
	}
	got, err := measure(bytes.NewReader(raw), module, check)
	if err != nil {
		return say(errOut, 2, "%v", err)
	}
	lines, ok := verdict(check, got)
	for _, l := range lines {
		_, _ = fmt.Fprintln(out, l)
	}
	if !ok {
		return say(errOut, 1, "below the floor CI enforces (.coverctl.yaml); add tests, don't lower the floor")
	}
	return 0
}

// suiteArgs is the gate's one test run: every package, -race, the same
// hang guard as the measurement, and -coverpkg over the floors in check
// when there are any. -race makes the cover mode atomic: a block still
// counts as covered when any test ran it, which is all a floor reads.
// With floors in check nothing is taken from go's test cache (-count=1), as
// the floors' own run took nothing: a rerun of a commit runs the tests again.
func suiteArgs(check []floor, profile string) []string {
	args := []string{"test", "-race", "-timeout=" + measureTimeout}
	if len(check) > 0 {
		var coverpkg []string
		for _, f := range check {
			coverpkg = append(coverpkg, "./"+f.Dir+"/...")
		}
		args = append(args, "-count=1", "-coverpkg="+strings.Join(coverpkg, ","), "-coverprofile="+profile)
	}
	return append(args, "./...")
}

// maxTestOutput bounds the test output a failed measurement shows: without
// -v, go test prints only the failing tests and a line per package.
const maxTestOutput = 64 << 10

// tail is the last max bytes of b, from a line start, marked as cut.
func tail(b []byte, max int) []byte {
	if len(b) <= max {
		return b
	}
	b = b[len(b)-max:]
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	return append([]byte("[earlier output cut]\n"), b...)
}

// say writes one "coverfloor: " line to w and returns code, the exit status
// it goes with. A write that fails has nowhere better to go.
func say(w io.Writer, code int, format string, a ...any) int {
	_, _ = fmt.Fprintf(w, "coverfloor: "+format+"\n", a...)
	return code
}

func goOutput(args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.Command("go", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// loadFloors reads the domains of a coverctl config. Each domain's match
// is the pair "./dir" and "./dir/...", a package subtree.
func loadFloors(file string) ([]floor, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Policy struct {
			Domains []struct {
				Name  string   `yaml:"name"`
				Match []string `yaml:"match"`
				Min   float64  `yaml:"min"`
			} `yaml:"domains"`
		} `yaml:"policy"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	var floors []floor
	for _, d := range cfg.Policy.Domains {
		if len(d.Match) == 0 {
			return nil, fmt.Errorf("%s: domain %s matches nothing", file, d.Name)
		}
		dir := path.Clean(strings.TrimSuffix(strings.TrimPrefix(d.Match[0], "./"), "/..."))
		floors = append(floors, floor{Name: d.Name, Dir: dir, Min: d.Min})
	}
	return floors, nil
}

// touched are the floors a change to the given paths can move: a Go file in
// a floor's subtree, outside testdata, or a file that moves every floor.
func touched(floors []floor, changed []string) []floor {
	var hit []floor
	for _, f := range floors {
		for _, p := range changed {
			if slices.Contains(everything, p) || within(p, f.Dir) {
				hit = append(hit, f)
				break
			}
		}
	}
	return hit
}

func within(p, dir string) bool {
	return strings.HasSuffix(p, ".go") && strings.HasPrefix(p, dir+"/") &&
		!slices.Contains(strings.Split(p, "/"), "testdata")
}

// reaching are the packages whose tests can run a floor's code: each test
// binary (an import path ending .test) whose dependencies include a package
// in a floor's subtree names the package it tests. list is `go list -test`
// output, one package per line, its dependencies after each "|".
func reaching(list io.Reader, module string, floors []floor) []string {
	set := map[string]bool{}
	sc := bufio.NewScanner(list)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<26)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), "|")
		tested, ok := strings.CutSuffix(fields[0], ".test")
		if !ok {
			continue
		}
		for _, dep := range fields[1:] {
			dep, _, _ = strings.Cut(dep, " ")
			rel, ok := strings.CutPrefix(dep, module+"/")
			if ok && inFloor(rel, floors) {
				set["./"+strings.TrimPrefix(tested, module+"/")] = true
				break
			}
		}
	}
	pkgs := make([]string, 0, len(set))
	for p := range set {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)
	return pkgs
}

func inFloor(rel string, floors []floor) bool {
	for _, f := range floors {
		if rel == f.Dir || strings.HasPrefix(rel, f.Dir+"/") {
			return true
		}
	}
	return false
}

// measure reads a coverage profile and sums each floor's statements. With
// -coverpkg every test binary reports every block, so a block counts once,
// covered if any binary ran it.
func measure(profile io.Reader, module string, floors []floor) (map[string]figure, error) {
	type block struct {
		stmts   int
		covered bool
	}
	blocks := map[string]*block{}
	sc := bufio.NewScanner(profile)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<26)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "mode: ") {
		return nil, errors.New("not a coverage profile: no mode line")
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || !strings.Contains(fields[0], ":") {
			return nil, fmt.Errorf("not a coverage block: %q", line)
		}
		stmts, err1 := strconv.Atoi(fields[1])
		count, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("not a coverage block: %q", line)
		}
		b, ok := blocks[fields[0]]
		if !ok {
			b = &block{stmts: stmts}
			blocks[fields[0]] = b
		}
		b.covered = b.covered || count > 0
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	got := map[string]figure{}
	for key, b := range blocks {
		file, _, _ := strings.Cut(key, ":")
		rel, ok := strings.CutPrefix(file, module+"/")
		if !ok {
			continue
		}
		for _, f := range floors {
			if strings.HasPrefix(rel, f.Dir+"/") {
				fig := got[f.Name]
				fig.Statements += b.stmts
				if b.covered {
					fig.Covered += b.stmts
				}
				got[f.Name] = fig
			}
		}
	}
	return got, nil
}

// verdict is a line per floor and whether every one holds. A floor with no
// statements measured fails: it was meant to be checked and was not.
func verdict(floors []floor, got map[string]figure) ([]string, bool) {
	ok := true
	var lines []string
	for _, f := range floors {
		fig, measured := got[f.Name]
		min := strconv.FormatFloat(f.Min, 'f', -1, 64)
		switch {
		case !measured || fig.Statements == 0:
			ok = false
			lines = append(lines, fmt.Sprintf("%s  no statements measured FAIL", f.Name))
		case fig.percent() < f.Min:
			ok = false
			lines = append(lines, fmt.Sprintf("%s  %.1f%% < %s%% FAIL", f.Name, fig.percent(), min))
		default:
			lines = append(lines, fmt.Sprintf("%s  %.1f%% ≥ %s%% ok", f.Name, fig.percent(), min))
		}
	}
	return lines, ok
}

func names(floors []floor) string {
	var n []string
	for _, f := range floors {
		n = append(n, f.Name)
	}
	return strings.Join(n, ", ")
}

// measureTimeout bounds the measurement's go test. go's default is ten
// minutes of wall clock, and a gate on a loaded machine ran into it while
// every test passed. Sixty minutes stops a hang, not a slow machine: the
// same reasoning as lint's and test's limits in .warden.yaml.
const measureTimeout = "60m"

// testArgs is the measurement's go test: every test that reaches a floor,
// with -coverpkg over the floors.
func testArgs(coverpkg []string, profile string, pkgs []string) []string {
	return append([]string{"test", "-count=1", "-timeout=" + measureTimeout,
		"-coverpkg=" + strings.Join(coverpkg, ","), "-coverprofile=" + profile}, pkgs...)
}

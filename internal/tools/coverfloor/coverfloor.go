// Command coverfloor checks, at the pre-push gate, the coverage floors CI
// enforces (.coverctl.yaml, #316), for only the floored packages a push
// touches.
//
// CI measures each floor with -coverpkg over every package's tests, so a
// package's figure counts what any test reaches. coverfloor measures the
// same thing for the floors a push touches: it runs the tests of every
// package that imports one (directly or from its tests) with -coverpkg set
// to those floors, merges the blocks the way a -coverpkg profile needs, and
// compares each with its minimum. A test that cannot reach a package cannot
// cover it, so the figure is CI's, not a lower bound.
//
// The changed paths come from warden (WARDEN_CHANGED_FILES, one per line);
// without them it refuses, rather than pass a push nothing was measured for.
// A push that touches no floored package exits at once, running nothing. A
// change to .coverctl.yaml, go.mod or go.sum measures every floor.
//
// It is in this repository, not coverctl, so a box's gate needs no new tool
// on PATH (the tool guard watches every binary a gate runs).
package main

import (
	"bufio"
	"bytes"
	"errors"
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
	os.Exit(run(os.Stdout, os.Stderr))
}

func run(out, errOut io.Writer) int {
	floors, err := loadFloors(".coverctl.yaml")
	if err != nil {
		return say(errOut, 2, "%v", err)
	}
	changed, set := os.LookupEnv("WARDEN_CHANGED_FILES")
	if !set {
		return say(errOut, 2, "WARDEN_CHANGED_FILES is not set: run it from the warden gate")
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
	args := append([]string{"test", "-count=1", "-coverpkg=" + strings.Join(coverpkg, ","),
		"-coverprofile=" + profile.Name()}, pkgs...)
	cmd := exec.Command("go", args...)
	cmd.Stdout, cmd.Stderr = io.Discard, errOut
	if err := cmd.Run(); err != nil {
		return say(errOut, 1, "the tests that measure %s failed (%v); the test step says why", names(check), err)
	}
	raw, err := os.ReadFile(profile.Name())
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

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A gate step that allows itself longer than the phase timeout is cut off by
// kiln before its own limit, and the run ends without a verdict (#424).
// doctor names each such step before a run does.
func TestStepsLongerThanThePhaseTimeout(t *testing.T) {
	const own = `commands:
  lint: "golangci-lint run --allow-parallel-runners --timeout=60m ./..."
  test: "go test -race -timeout=60m ./..."
  vet: "go vet ./..."
steps:
  pre_commit: [lint]
  pre_push: [credentials, vet, test, lint]
`
	for name, c := range map[string]struct {
		yaml  string
		phase time.Duration
		want  []string // "step=limit"
	}{
		"this repository's own gate":    {own, 45 * time.Minute, []string{"lint=1h0m0s", "test=1h0m0s"}},
		"a phase longer than each step": {own, 90 * time.Minute, nil},
		"a phase as long as the step":   {own, time.Hour, nil},
		"no phase timeout":              {own, 0, nil},
		"the flag with a space": {`commands: {lint: "golangci-lint run --timeout 50m"}
steps: {pre_push: [lint]}`, 45 * time.Minute, []string{"lint=50m0s"}},
		"warden's own timeout": {`commands: {e2e: "make e2e"}
timeouts: {e2e: 2h}
steps: {pre_push: [e2e]}`, 45 * time.Minute, []string{"e2e=2h0m0s"}},
		// warden's limit ends the step, whatever its tools allow.
		"warden's timeout shorter than the flag": {`commands: {lint: "golangci-lint run --timeout=60m"}
timeouts: {lint: 30m}
steps: {pre_push: [lint]}`, 45 * time.Minute, nil},
		// "0" is warden's explicit no-limit: the flag still bounds the tool.
		"warden's no-limit marker": {`commands: {lint: "golangci-lint run --timeout=60m"}
timeouts: {lint: "0"}
steps: {pre_push: [lint]}`, 45 * time.Minute, []string{"lint=1h0m0s"}},
		"a step only before a commit": {`commands: {lint: "golangci-lint run --timeout=60m"}
steps: {pre_commit: [lint], pre_push: []}`, 45 * time.Minute, nil},
		"a quoted duration": {`commands: {test: "go test -timeout '60m' ./...", lint: "golangci-lint run --timeout=\"50m\""}
steps: {pre_push: [test, lint]}`, 45 * time.Minute, []string{"lint=50m0s", "test=1h0m0s"}},
		// Inside a quoted argument it is that argument's text, no flag.
		"a flag's text inside a quoted argument": {`commands: {test: "go test -run 'TestCLI/accepts -timeout=60m flag' ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, nil},
		"a quote never closed": {`commands: {test: "go test -timeout=60m './..."}
steps: {pre_push: [test]}`, 45 * time.Minute, nil},
		"a line continued": {`commands: {test: "go test \\\n-timeout=60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"a line continued in double quotes": {`commands: {test: "go test -timeout=\"60\\\nm\" ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		// A flag bounds one tool, go test's each package: warden's limit is the step's.
		"warden's timeout longer than the flag": {`commands: {test: "go test -p 1 -timeout=30m ./..."}
timeouts: {test: 2h}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=2h0m0s"}},
		"a flag in a compound command": {`commands: {test: "go test -timeout=5m ./... && make e2e"}
timeouts: {test: 2h}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=2h0m0s"}},
		"a flag on one line of several": {"commands: {test: \"go test -timeout=5m ./...\\nmake e2e\"}\ntimeouts: {test: 2h}\nsteps: {pre_push: [test]}",
			45 * time.Minute, []string{"test=2h0m0s"}},
		// As go test and golangci-lint read it: the last one counts.
		"a flag given twice": {`commands: {test: "go test -timeout=5m -timeout 60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"a comment": {`commands: {test: "go test -timeout=60m ./... # was: -timeout=5m"}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"a hash inside a word": {`commands: {test: "go test -run=a#b -timeout=60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"a block with its last newline": {"commands:\n  test: |\n    go test -timeout=60m ./...\nsteps: {pre_push: [test]}",
			45 * time.Minute, []string{"test=1h0m0s"}},
		// Without warden's limit a flag is the least the step allows itself.
		"a flag before a pipe": {`commands: {test: "go test -timeout=60m ./... | tee out"}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"the longest flag of several commands": {`commands: {test: "go vet -timeout=5m ./... && go test -timeout=60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"after -- an argument": {`commands: {test: "grep -- --timeout=60m file"}
steps: {pre_push: [test]}`, 45 * time.Minute, nil},
		"a redirection right after the flag": {`commands: {test: "go test ./... -timeout=60m>test.log"}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"a redirection's target": {`commands: {test: "go test -timeout=60m ./... > -timeout=5m 2>&1"}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"a redirection is no second command": {`commands: {test: "go test -timeout=60m ./... 2>&1 >out"}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"an operator quoted": {`commands: {test: "go test -run 'A|B' -timeout=60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		// Only golangci-lint's and go test's flag: another program's argument is its data.
		"another program's argument": {`commands: {fixture: "printf '%s\\n' --timeout=60m"}
steps: {pre_push: [fixture]}`, 45 * time.Minute, nil},
		"go test's long name of the flag": {`commands: {test: "go test -test.timeout=60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"go test as another program's arguments": {`commands: {fixture: "printf '%s\\n' go test -timeout=60m >fixture"}
steps: {pre_push: [fixture]}`, 45 * time.Minute, nil},
		"another flag's value like a timeout": {`commands: {test: "go test -timeout=60m -run '-timeout=x|TestAPI' ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		"behind timeout(1)": {`commands: {test: "timeout 10m go test -timeout=60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, nil},
		"go, but no test": {`commands: {vet: "go vet -timeout=60m ./..."}
steps: {pre_push: [vet]}`, 45 * time.Minute, nil},
		"behind a variable": {`commands: {test: "GOMAXPROCS=2 /usr/local/go/bin/go test -timeout=60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, []string{"test=1h0m0s"}},
		// A wrapper may bound the tool itself (timeout 10m): not judged by the flag.
		"behind a wrapper": {`commands: {test: "nice -n 15 go test -timeout=60m ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, nil},
		// go test's -timeout=0 is no limit: the last one counts.
		"a limit taken back": {`commands: {test: "go test -timeout=60m -timeout=0 ./..."}
steps: {pre_push: [test]}`, 45 * time.Minute, nil},
		"the test binary's own arguments": {`commands: {test: "go test ./... -args -timeout=60m"}
steps: {pre_push: [test]}`, 45 * time.Minute, nil},
		"a here-document": {"commands:\n  fixture: |\n    cat <<'EOF' >fixture\n    go test -timeout=60m ./...\n    EOF\nsteps: {pre_push: [fixture]}",
			45 * time.Minute, nil},
		"a flag that is no duration": {`commands: {lint: "tool --timeout=soon"}
steps: {pre_push: [lint]}`, 45 * time.Minute, nil},
		"another flag's name": {`commands: {lint: "tool --read-timeout=60m"}
steps: {pre_push: [lint]}`, 45 * time.Minute, nil},
		"not yaml": {"commands: [", 45 * time.Minute, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for _, s := range stepsOverPhase([]byte(c.yaml), c.phase) {
				got = append(got, s.step+"="+s.limit.String())
			}
			if strings.Join(got, " ") != strings.Join(c.want, " ") {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

const longLint = `commands:
  lint: "golangci-lint run --timeout=60m ./..."
steps:
  pre_push: [lint]
`

// gateBox is a checkout whose committed .warden.yaml is gate, with an
// installed unit carrying env (none when nil), run by doctor from a shell
// whose KILN_PHASE_TIMEOUT is shell.
func gateBox(t *testing.T, gate string, env map[string]string, shell string) {
	t.Helper()
	repo := unitBox(t, env)
	repo.Commit("gate", ".warden.yaml", gate)
	t.Setenv("KILN_PHASE_TIMEOUT", shell)
}

// `kiln doctor` runs the check on the commit's .warden.yaml, against the
// phase timeout the box runs with: its unit's, not this shell's (#383).
func TestDoctorWarnsOfAStepLongerThanTheBoxsPhaseTimeout(t *testing.T) {
	gateBox(t, longLint, map[string]string{"KILN_PHASE_TIMEOUT": "45m"}, "2h")

	out, _, _ := capture(t, "doctor")

	line := lineOf(out, `step "lint"`)
	if !reportHas(out, "warn", `step "lint"`) || !strings.Contains(line, "1h0m0s") || !strings.Contains(line, "45m0s") ||
		!strings.Contains(line, "KILN_PHASE_TIMEOUT") || !strings.Contains(line, "the box's unit") {
		t.Errorf("doctor does not warn that lint's 60 minutes exceed the unit's 45-minute phase timeout:\n%s", out)
	}
}

// Without a unit the shell's phase timeout is the one, named as such.
func TestDoctorReadsThisShellsPhaseTimeoutWithoutAUnit(t *testing.T) {
	gateBox(t, longLint, nil, "")
	out, _, _ := capture(t, "doctor")
	if line := lineOf(out, `step "lint"`); !strings.Contains(line, "45m0s") || !strings.Contains(line, "this shell") {
		t.Errorf("doctor does not judge lint against this shell's default 45 minutes: %q\n%s", line, out)
	}

	gateBox(t, longLint, nil, "2h")
	out, _, _ = capture(t, "doctor")
	if reportHas(out, "warn", `step "lint"`) {
		t.Errorf("a phase timeout of 2h covers lint's 60 minutes, still warned:\n%s", out)
	}
}

// A step's name is the repository's: printed quoted, it cannot start a
// line of the report of its own.
func TestDoctorQuotesAStepsName(t *testing.T) {
	gateBox(t, `commands: {"lint\n  ok    forged": "golangci-lint run --timeout=60m"}
steps: {pre_push: ["lint\n  ok    forged"]}
`, nil, "")
	out, _, _ := capture(t, "doctor")
	if strings.Contains(out, "\n  ok    forged") || !strings.Contains(out, `step "lint\n  ok    forged"`) {
		t.Errorf("the step's name was not quoted:\n%s", out)
	}
}

// The gate file is read from the commit, not the working tree, and a link
// there is never followed: doctor says it cannot read it.
func TestDoctorFollowsNoLinkForTheGateFile(t *testing.T) {
	repo := unitBox(t, nil)
	dir := repo.Dir
	outside := filepath.Join(t.TempDir(), "gate.yaml")
	if err := os.WriteFile(outside, []byte(longLint), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, ".warden.yaml")); err != nil {
		t.Fatal(err)
	}
	repo.Git("add", ".warden.yaml")
	repo.Git("commit", "-q", "-m", "link")
	t.Setenv("KILN_PHASE_TIMEOUT", "")

	out, _, _ := capture(t, "doctor")

	if reportHas(out, "warn", `step "lint"`) {
		t.Errorf("doctor read the gate through a link:\n%s", out)
	}
	if !reportHas(out, "?", "gate step limits") || !strings.Contains(lineOf(out, "gate step limits"), "not a regular file") {
		t.Errorf("doctor does not say it cannot read the linked gate file:\n%s", out)
	}
}

// The gate a run of the commit gets is the commit's: a working tree without
// the file does not hide it.
func TestDoctorReadsTheCommitsGateWithoutOneInTheWorkingTree(t *testing.T) {
	gateBox(t, longLint, nil, "")
	if err := os.Remove(".warden.yaml"); err != nil {
		t.Fatal(err)
	}
	out, _, _ := capture(t, "doctor")
	if !reportHas(out, "warn", `step "lint"`) {
		t.Errorf("doctor did not read the commit's gate file:\n%s", out)
	}
}

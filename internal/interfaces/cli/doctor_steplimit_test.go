package cli

import (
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
		// The shorter limit ends the step first.
		"warden's timeout shorter than the flag": {`commands: {lint: "golangci-lint run --timeout=60m"}
timeouts: {lint: 30m}
steps: {pre_push: [lint]}`, 45 * time.Minute, nil},
		// "0" is warden's explicit no-limit: the flag still bounds the tool.
		"warden's no-limit marker": {`commands: {lint: "golangci-lint run --timeout=60m"}
timeouts: {lint: "0"}
steps: {pre_push: [lint]}`, 45 * time.Minute, []string{"lint=1h0m0s"}},
		"a step only before a commit": {`commands: {lint: "golangci-lint run --timeout=60m"}
steps: {pre_commit: [lint], pre_push: []}`, 45 * time.Minute, nil},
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

// `kiln doctor` runs the check on the repository's .warden.yaml, against
// the phase timeout it would run with.
func TestDoctorWarnsOfAStepLongerThanThePhaseTimeout(t *testing.T) {
	repo := repoWith(t, "")
	repo.Write(".warden.yaml", `commands:
  lint: "golangci-lint run --timeout=60m ./..."
steps:
  pre_push: [lint]
`)
	t.Setenv("KILN_PHASE_TIMEOUT", "")

	out, _, _ := capture(t, "doctor")

	line := lineOf(out, "step lint")
	if !reportHas(out, "warn", "step lint") || !strings.Contains(line, "1h0m0s") || !strings.Contains(line, "45m0s") ||
		!strings.Contains(line, "KILN_PHASE_TIMEOUT") {
		t.Errorf("doctor does not warn that lint's 60 minutes exceed the 45-minute phase timeout:\n%s", out)
	}

	t.Setenv("KILN_PHASE_TIMEOUT", "2h")
	out, _, _ = capture(t, "doctor")
	if reportHas(out, "warn", "step lint") {
		t.Errorf("a phase timeout of 2h covers lint's 60 minutes, still warned:\n%s", out)
	}
}

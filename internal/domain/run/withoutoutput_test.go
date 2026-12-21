package run

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Every command's output goes, not only the first one's: a chain can hold two
// failed commands (a gate and the scanner after it, a joined cleanup), and
// errors.As finds only the first (#307).
func TestWithoutOutputDropsEveryCommandsOutput(t *testing.T) {
	err := errors.Join(
		fmt.Errorf("gate: %w", &exitErr{cmd: "warden run pre-push", code: 1, stderr: "token SECRETONE"}),
		fmt.Errorf("scan: %w", &exitErr{cmd: "nox scan .", code: 2, stderr: "token SECRETTWO"}),
	)

	got := WithoutOutput(err)

	for _, secret := range []string{"SECRETONE", "SECRETTWO"} {
		if strings.Contains(got, secret) {
			t.Errorf("kept a command's output %q:\n%s", secret, got)
		}
	}
	for _, want := range []string{"gate", "warden run pre-push: exit 1", "scan", "nox scan .: exit 2"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %q:\n%s", want, got)
		}
	}
}

// Kiln's own words are kept whole, and no error is no text.
func TestWithoutOutputKeepsAPlainError(t *testing.T) {
	if got := WithoutOutput(errors.New("pipeline: no artifact")); got != "pipeline: no artifact" {
		t.Errorf("got %q, want it verbatim", got)
	}
	if got := WithoutOutput(nil); got != "" {
		t.Errorf("WithoutOutput(nil) = %q, want empty", got)
	}
}

// A command whose output the wrapping repeated as plain text leaves nothing
// behind: the fallback keeps only what kiln knows to be safe, every
// command's summary.
func TestWithoutOutputFallsBackWhenACommandIsReformatted(t *testing.T) {
	pushed := &exitErr{cmd: "docker push acme/app", code: 1, stderr: "denied: token SECRETONE"}
	// The shape warden attest's error had: the command, then its output
	// again as plain text, where no Summary can reach it.
	err := errors.Join(
		fmt.Errorf("push: %w: %s", pushed, pushed.stderr),
		fmt.Errorf("sign: %w", &exitErr{cmd: "cosign sign", code: 1, stderr: "SECRETTWO"}),
	)

	got := WithoutOutput(err)

	if strings.Contains(got, "SECRETONE") || strings.Contains(got, "SECRETTWO") {
		t.Errorf("kept a command's output:\n%s", got)
	}
	for _, want := range []string{"docker push acme/app: exit 1", "cosign sign: exit 1"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %q:\n%s", want, got)
		}
	}
}

// truncated is a wrapping that shows only the start of what it wraps, so
// the command's text is not in it verbatim.
type truncated struct{ err error }

func (t truncated) Error() string { return "push: " + t.err.Error()[:48] }
func (t truncated) Unwrap() error { return t.err }

// A command whose text the wrapping did not keep verbatim cannot be found
// and replaced, and what is left of it may still hold its output: only the
// summaries are kept.
func TestWithoutOutputFallsBackWhenACommandsTextIsNotKeptWhole(t *testing.T) {
	pushed := &exitErr{cmd: "docker push", code: 1, stderr: "denied: SECRETONE, and the rest of the line"}

	got := WithoutOutput(truncated{pushed})

	if strings.Contains(got, "SECRETONE") {
		t.Errorf("kept a command's output:\n%s", got)
	}
	if got != "docker push: exit 1" {
		t.Errorf("got %q, want only the summary", got)
	}
}

package prove

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// deprecation is what warden >= 0.49.0 prints on stderr for a .warden.yaml
// that still has `hooks:` (#362): a warning, not the reason.
const deprecation = "warden: `hooks:` in .warden.yaml is deprecated and has no effect: hooks are installed per clone (#474)."

// failingGate is a fake warden whose run fails with stderr holding only the
// warning, and writes body as its timings.
func failingGate(body string) *execx.Fake {
	return fakeRepo().
		On("warden run pre-commit --timings-json", execx.Response{ExitCode: 2, Stderr: newUsage}).
		On("warden run pre-push --attest-only", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
			if i := slices.Index(c.Args, "--timings-json"); i >= 0 && body != "" {
				if err := os.WriteFile(c.Args[i+1], []byte(body), 0o600); err != nil {
					return execx.Result{}, err
				}
			}
			return execx.Result{ExitCode: 1, Stderr: deprecation},
				&execx.ExitError{Cmd: "warden run pre-push --attest-only", Code: 1, Stderr: deprecation}
		}})
}

// #362: a failed gate is reported by the step that failed, as warden's
// timings say, never by what warden printed on stderr.
func TestAFailedGateIsReportedByItsFailedStepNotItsStderr(t *testing.T) {
	steps := `{"step":"lint","batch":1,"status":"pass","outcome":"executed","duration_ms":300},` +
		`{"step":"test","batch":2,"status":"fail","outcome":"executed","duration_ms":500},` +
		`{"step":"vet","batch":2,"status":"error","outcome":"executed","duration_ms":10}`
	_, err := proveTimed(t, failingGate(doc(steps, `{"index":1,"duration_ms":0}`)), false)
	if !errors.Is(err, ports.ErrGateFailed) {
		t.Fatalf("err = %v, want ErrGateFailed", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "test, vet failed") {
		t.Errorf("err = %q, want it to name the failed steps", msg)
	}
	if strings.Contains(msg, "deprecated") || strings.Contains(msg, "hooks:") {
		t.Errorf("err = %q quotes warden's stderr", msg)
	}
	var ee *execx.ExitError
	if code, ok := execx.ExitCode(err); !ok || code != 1 || !errors.As(err, &ee) {
		t.Errorf("the exit is no longer reachable from the error: %v", err)
	}
	// The ledger and the check say the same, and nothing warden printed.
	r := run.New("abc123", "refs/heads/main", "push", false, "o/r")
	r.Fail(err)
	_, title, summary := ports.ProveSummary(false, "", err)
	for where, text := range map[string]string{"ledger": r.Error, "check": title + " " + summary} {
		if !strings.Contains(text, "steps test, vet failed") || strings.Contains(text, "deprecated") {
			t.Errorf("the %s says %q, want the failed steps and no stderr", where, text)
		}
	}
}

// Without timings (an older warden, or a document kiln could not check) the
// reason is the command's exit and where the output is, still never stderr.
func TestAFailedGateWithoutTimingsPointsToTheBoxLog(t *testing.T) {
	_, err := proveTimed(t, failingGate(""), false)
	if !errors.Is(err, ports.ErrGateFailed) {
		t.Fatalf("err = %v, want ErrGateFailed", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "deprecated") {
		t.Errorf("err = %q quotes warden's stderr", msg)
	}
	if !strings.Contains(msg, "exit 1") || !strings.Contains(msg, "box log") {
		t.Errorf("err = %q, want the exit and a pointer to the box log", msg)
	}
}

// warden ADR 0019: a step stopped at its timeout failed the gate, and the
// reason says so in its own words, beside the steps that failed.
func TestATimedOutStepIsNamedInTheReason(t *testing.T) {
	for name, tc := range map[string]struct{ steps, want string }{
		"alone": {
			steps: `{"step":"lint","batch":1,"status":"pass","outcome":"executed","duration_ms":300},` +
				`{"step":"slow","batch":2,"status":"timed_out","outcome":"executed","duration_ms":500}`,
			want: "step slow timed out (warden run pre-push",
		},
		"beside a failure": {
			steps: `{"step":"test","batch":1,"status":"fail","outcome":"executed","duration_ms":300},` +
				`{"step":"slow","batch":2,"status":"timed_out","outcome":"executed","duration_ms":500},` +
				`{"step":"e2e","batch":2,"status":"timed_out","outcome":"executed","duration_ms":500}`,
			want: "step test failed; steps slow, e2e timed out (warden run pre-push",
		},
	} {
		_, err := proveTimed(t, failingGate(doc(tc.steps, `{"index":1,"duration_ms":0}`)), false)
		if !errors.Is(err, ports.ErrGateFailed) {
			t.Fatalf("%s: err = %v, want ErrGateFailed", name, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %q, want it to say %q", name, err, tc.want)
		}
	}
}

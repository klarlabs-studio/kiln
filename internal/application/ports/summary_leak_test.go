package ports

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// printed is a failed command whose output carries a token, shaped as
// execx.ExitError is: Error with the output, Summary without.
type printed struct{}

func (printed) Error() string {
	return "warden run pre-push: exit 1: Authorization: Bearer SECRETTOKEN"
}
func (printed) Summary() string { return "warden run pre-push: exit 1" }

// No check summary carries a command's output (#56, #307): not the gate's, in
// any of the prove check's branches, and not a publisher's. The check is
// public on the pull request; what it says is kiln's conclusion.
func TestNoCheckSummaryCarriesACommandsOutput(t *testing.T) {
	gate := printed{}
	for name, build := range map[string]func() (Conclusion, string, string){
		"gate failed": func() (Conclusion, string, string) {
			return ProveSummary(false, "", fmt.Errorf("%w: %w", ErrGateFailed, gate))
		},
		"oversubscribed": func() (Conclusion, string, string) {
			return ProveSummary(false, "", fmt.Errorf("%w: %w (load 9.1)", ErrOversubscribed, fmt.Errorf("%w: %w", ErrGateFailed, gate)))
		},
		"self-oversubscribed": func() (Conclusion, string, string) {
			return ProveSummary(false, "", fmt.Errorf("%w: %w", ErrSelfOversubscribed, fmt.Errorf("%w: %w", ErrGateFailed, gate)))
		},
		"provenance unpublished": func() (Conclusion, string, string) {
			return ProveSummary(false, "", fmt.Errorf("%w: git push: %w", ErrProvenanceUnpublished, gate))
		},
		"host failed": func() (Conclusion, string, string) {
			return ProveSummary(false, "", fmt.Errorf("%w: %w", ErrHostFailed, gate))
		},
		"tool missing": func() (Conclusion, string, string) {
			return ProveSummary(false, "", fmt.Errorf("%w: prove.setup failed: %w", ErrToolMissing, gate))
		},
		"gate unavailable": func() (Conclusion, string, string) {
			return ProveSummary(false, "", fmt.Errorf("%w: %w", ErrGateUnavailable, gate))
		},
		"two commands failed": func() (Conclusion, string, string) {
			return ProveSummary(false, "", errors.Join(fmt.Errorf("%w: %w", ErrGateFailed, gate), gate))
		},
		"publish failed": func() (Conclusion, string, string) {
			return PublishSummary(nil, fmt.Errorf("publish: cosign sign: %w", gate))
		},
		"task not applicable": func() (Conclusion, string, string) {
			return TaskSummary(errors.Join(&NotApplicableError{Task: "sarif", Path: "scripts/sarif.sh"}, gate), false, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, title, body := build()
			if strings.Contains(title, "SECRETTOKEN") || strings.Contains(body, "SECRETTOKEN") {
				t.Fatalf("the check carries the command's output:\ntitle: %s\nbody: %s", title, body)
			}
			if name != "host failed" && !strings.Contains(body, gate.Summary()) {
				t.Errorf("the check lost which command failed and how:\n%s", body)
			}
		})
	}
}

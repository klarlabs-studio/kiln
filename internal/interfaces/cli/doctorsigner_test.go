package cli

import (
	"strings"
	"testing"
)

// #246 review: a repository whose gate signs with an SSH key, on a box that
// names no SSH signer for the source summary, ships summaries a consumer
// pinning that key rejects. Doctor says so.
func TestDoctorWarnsWhenTheSummarySignerDiffersFromTheGates(t *testing.T) {
	repo := repoWith(t, "")
	t.Setenv("KILN_WARDEN_SIGNER", "")
	repo.Write(".warden.yaml", "signing:\n  signer: ssh\n  ssh_key: ~/.ssh/gate\n")
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "KILN_WARDEN_SIGNER=ssh") {
		t.Errorf("no warning about the summary signer:\n%s", out)
	}

	t.Setenv("KILN_WARDEN_SIGNER", "ssh")
	t.Setenv("KILN_WARDEN_SSH_KEY", "/keys/gate")
	out, _, _ = capture(t, "doctor")
	if strings.Contains(out, "KILN_WARDEN_SIGNER=ssh") {
		t.Errorf("warned with the ssh signer named:\n%s", out)
	}
}

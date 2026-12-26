package cli

import (
	"strings"
	"testing"
)

// doctor says that the box counts ADR 0021 dry, and that nothing is skipped.
func TestDoctorSaysTheSameTreeCountIsDry(t *testing.T) {
	repoWith(t, publishingPipeline)
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "KILN_SAME_TREE=dry") || !strings.Contains(out, "nothing is skipped") {
		t.Errorf("doctor does not say the count is dry:\n%s", out)
	}

	t.Setenv("KILN_SAME_TREE", "off")
	out, _, _ = capture(t, "doctor")
	if strings.Contains(out, "KILN_SAME_TREE=dry") {
		t.Errorf("doctor says dry with the count off:\n%s", out)
	}
}

package cli

import (
	"strconv"
	"strings"
	"testing"
)

// A box on its own user reads the operator's retry requests (ADR 0018) from
// a directory only the operator can write: the unit names it and the
// operator's uid, and the root script makes it the operator's, 0755, under
// ancestors only root can write. The box never creates it.
func TestABoxUserReadsRetryRequestsFromTheOperatorsDirectory(t *testing.T) {
	home := operatorHome(t)
	for goos, want := range map[string]string{"darwin": "/Library/Kiln/retry", "linux": "/var/lib/kiln/retry"} {
		t.Run(goos, func(t *testing.T) {
			p := testPlan(t, goos, home)
			if got := p.daemon.env["KILN_RETRY_DIR"]; got != want {
				t.Errorf("KILN_RETRY_DIR = %q, want %q", got, want)
			}
			if got := p.daemon.env["KILN_RETRY_UID"]; got != strconv.Itoa(p.opts.OperatorUID) {
				t.Errorf("KILN_RETRY_UID = %q, want the operator's %d", got, p.opts.OperatorUID)
			}
			script := p.script()
			for _, step := range []string{
				"RETRY_DIR='" + want + "'",
				"above the retry requests, is not owned by root",
				"above the retry requests, is writable by others",
				"[ ! -L \"$RETRY_DIR\" ] || die",
				"chown \"$OPERATOR\" \"$RETRY_DIR\"",
				"chmod 755 \"$RETRY_DIR\"",
			} {
				if !strings.Contains(script, step) {
					t.Errorf("the script lacks %q", step)
				}
			}
			if strings.Contains(script, "chown \"$BOX_USER\" \"$RETRY_DIR\"") || strings.Contains(script, "chmod 775 \"$RETRY_DIR\"") {
				t.Error("the box user could write its own retry requests")
			}
		})
	}
}

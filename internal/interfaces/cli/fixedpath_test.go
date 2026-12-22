package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The suite sees no PATH entry of the user running it (#325): a tool update
// there while the suite runs would make the tool guard refuse runs in tests
// that have nothing to do with it. Only TestMain's tool directory and root's
// system directories are on it.
func TestTheSuiteSeesNoPATHEntryOfTheUserRunningIt(t *testing.T) {
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		switch {
		case entry == "/usr/bin", entry == "/bin", entry == "/usr/sbin", entry == "/sbin":
		case strings.HasPrefix(entry, os.TempDir()) && strings.Contains(entry, "kiln-cli-slots-") && filepath.Base(entry) == "bin":
		default:
			t.Errorf("PATH holds %q, which the user running the suite may change while it runs", entry)
		}
	}
}

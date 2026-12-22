package daemon

import (
	"os"
	"testing"

	"go.klarlabs.de/kiln/internal/testpath"
)

// TestMain keeps every server these tests boot off the machine's real build
// line: kilnd's runs wait in it (#196), and the default slot directory is the
// cache of the user running the suite, which may be a live box's. Load
// admission is off; a test that wants a full machine sets its own slots.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kiln-daemon-slots-")
	if err != nil {
		panic(err)
	}
	for k, v := range map[string]string{"KILN_SLOT_DIR": dir, "KILN_ADMIT_LOAD": "0"} {
		if err := os.Setenv(k, v); err != nil {
			panic(err)
		}
	}
	// Nor the PATH of the user running the suite (#325): the tool guard
	// refuses a run when a tool on it changed, and that user's tools may
	// update while the suite runs.
	path, err := testpath.Fixed(dir, testpath.Tools{Required: []string{"git"}})
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("PATH", path); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/watch"
)

// #412: kiln status names a held rerun while the box's list holds it, and
// nothing once the list is gone (the setting switched off).
func TestStatusSaysOnlyWhatIsHeld(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("a", 40)
	file := filepath.Join(dir, watch.WaitingRerunsFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `{"reruns":[{"ref":"refs/pull/7/head","sha":"` + sha + `"}]}`
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	printWaitingReruns(IO{Out: &out, Err: &out}, dir)
	if !strings.Contains(out.String(), "refs/pull/7/head") {
		t.Errorf("held, status says %q", out.String())
	}

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	printWaitingReruns(IO{Out: &out, Err: &out}, dir)
	if out.Len() != 0 {
		t.Errorf("nothing held, status says %q", out.String())
	}
}

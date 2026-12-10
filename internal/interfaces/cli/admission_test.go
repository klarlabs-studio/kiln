package cli

import (
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// Every watch path holds a gate for the machine's load as the operator set
// it: a box that ignored KILN_ADMIT_LOAD would start gates the operator asked
// it to hold.
func TestTheWatcherAdmitsBuildsByTheConfiguredLoad(t *testing.T) {
	repo := t.TempDir()
	deps := &boot.Deps{
		Dir:   repo,
		Store: store.NewFile(filepath.Join(repo, ".kiln", "runs.json")),
		Log:   obs.Discard(),
		Env:   envconfig.Env{AdmitLoad: 1.5, AdmitWait: 3 * time.Minute},
	}

	w := newWatcher(deps, false)
	if w.Load == nil {
		t.Fatal("watcher has no load probe; admission can never hold a build")
	}
	if w.AdmitBelow != 1.5 || w.AdmitWait != 3*time.Minute {
		t.Errorf("admission %v for %s, want 1.5 for 3m", w.AdmitBelow, w.AdmitWait)
	}
}

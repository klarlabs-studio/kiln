package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
	"go.klarlabs.de/kiln/internal/testpath"
)

// TestMain isolates the package from the machine it runs on.
//
// Every command boots, and boot claims <user cache>/kiln/go-build. Tests that
// build their own repository rather than going through the hermetic helper
// would otherwise create and mark that directory on the developer's machine.
// The helper still points KILN_GOCACHE at a temporary directory, so the wiring
// is exercised; this is only the floor beneath it.
//
// Every command also takes a machine build slot. A private slot directory
// keeps the suite from sharing the real ones and, on a box that is building,
// queueing behind it for the full wait before failing.
//
// And every watch tick is admitted by the machine's load (KILN_ADMIT_LOAD,
// default 2 per core). On a loaded machine a tick waits up to KILN_ADMIT_WAIT
// (10m): the suite hung on TestWatchOnceOnAFreshClone at load 52 until the
// test binary timed out. The machine's load must not decide a test; the
// admission tests set their own threshold through envconfig.Env.
func TestMain(m *testing.M) {
	if err := os.Setenv("KILN_ADMIT_LOAD", "0"); err != nil {
		panic(err)
	}
	if err := os.Setenv("KILN_GOCACHE", "off"); err != nil {
		panic(err)
	}
	dir, err := os.MkdirTemp("", "kiln-cli-slots-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("KILN_SLOT_DIR", dir); err != nil {
		panic(err)
	}
	// The tool guard's records outlive a run by design (#167); a test's
	// must never reach the cache of the user running the suite, which may
	// be a live box's.
	if err := os.Setenv("KILN_TOOLGUARD_DIR", filepath.Join(dir, "toolguard")); err != nil {
		panic(err)
	}
	// The git guard's too (#263): every box of the user reads them all.
	if err := os.Setenv("KILN_GITGUARD_DIR", filepath.Join(dir, "gitguard")); err != nil {
		panic(err)
	}
	// Nor the keychain of the user running the suite: kiln runs
	// /usr/bin/security by absolute path, so PATH cannot stand a script in for
	// it. Every test that wants one uses withStubKeychain.
	securityBinary = filepath.Join(dir, "no-security")
	// Nor the docker engine of the user running the suite, which may be the
	// live boxes': install asks the engine a box leaves. Resolving one only
	// reads docker's configuration. Tests of the check stand their own in
	// (askedEngines).
	leftEngineClean = func(context.Context, containerguard.Engine, string) error { return nil }
	// Doctor reads the installed boxes' units and looks for ~/.kube/config
	// (#181), and box install resolves paths against HOME. The developer's
	// real home — with live boxes and, often, a production kubeconfig —
	// must never be what a test reads. Tests that need a home set their own.
	if err := os.Setenv("HOME", filepath.Join(dir, "home")); err != nil {
		panic(err)
	}
	boxSystemUnitDirs = []string{filepath.Join(dir, "system-units")}
	boxUsersDir = filepath.Join(dir, "users")
	// Nor the machine's user database (review of #289): a test that needs
	// users names its own.
	boxUserUID = func(string) (int, error) { return 0, errors.New("no user database in tests") }
	boxAccountLookup = func(string) func(string) (boxAccount, error) {
		return func(string) (boxAccount, error) { return boxAccount{}, errors.New("no user database in tests") }
	}
	// Nor the PATH of the user running the suite (#325): the tool guard
	// refuses a run when a tool on it changed, and that user's tools may
	// update while the suite runs. The tests see git, docker where the
	// machine has it (TestAContextSwitchedBetweenBootsDoesNotMoveTheEngine
	// needs its CLI), each as it resolves now, and root's system
	// directories; a test that plants a tool prepends its own directory, as
	// before.
	path, err := testpath.Fixed(dir, testpath.Tools{Required: []string{"git"}, Optional: []string{"docker"}})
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

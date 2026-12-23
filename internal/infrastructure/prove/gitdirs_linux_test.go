//go:build linux

package prove

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// lockedBuffer is a bytes.Buffer the gate's stdout and stderr may write at
// once: they reach it through two writers, from two goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// requireLandlock skips without Landlock, except in the CI job that exists
// to prove it (KILN_TEST_LANDLOCK=1): a skipped proof there reads as
// coverage and is none.
func requireLandlock(t *testing.T) {
	t.Helper()
	if execx.LandlockAvailable() {
		return
	}
	if os.Getenv("KILN_TEST_LANDLOCK") == "1" {
		t.Fatal("KILN_TEST_LANDLOCK=1, but this kernel has no Landlock")
	}
	t.Skip("Landlock is not available on this kernel")
}

// #350 review, with the kernel: a setup that points the tree's .git at a
// directory outside it gains the gate nothing there. The real gate is a
// script that tries to write that directory, run confined by the real
// runner.
func TestAConfinedGateGainsNothingFromADotGitItsSetupRewrote(t *testing.T) {
	requireLandlock(t)
	t.Setenv("KILN_CONFINE", "required")
	for name, kind := range treeKinds {
		t.Run(name, func(t *testing.T) {
			useTreeKind(t, kind)
			repo := gittest.New(t)
			sha := repo.Commit("first", "a.txt", "x\n")
			elsewhere := strangeGitDir(t)
			planted := filepath.Join(elsewhere, "planted")

			gate := filepath.Join(t.TempDir(), "warden")
			script := "#!/bin/sh\n[ \"$2\" = pre-push ] || exit 0\n" +
				"if echo x > '" + planted + "' 2>/dev/null; then echo planted=yes; else echo planted=no; fi\n"
			if err := os.WriteFile(gate, []byte(script), 0o700); err != nil { //nolint:gosec // the test's gate
				t.Fatal(err)
			}
			var out lockedBuffer

			err := NewWarden(execx.NewSystem(), gate, "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: repo.Dir, SHA: sha, Policy: untrusted, Setup: pointDotGitAt(elsewhere), Output: &out,
			})
			if _, statErr := os.Stat(planted); statErr == nil {
				t.Fatalf("%s was written, which only the setup's .git names", elsewhere)
			}
			if kind(untrusted) {
				// A private tree whose .git is no directory any more is
				// refused before its gate (headIsTheCommit).
				if err == nil || strings.Contains(out.String(), "planted=") {
					t.Errorf("Prove: %v; want the run refused before its gate:\n%s", err, out.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("Prove: %v\n%s", err, out.String())
			}

			if !strings.Contains(out.String(), "planted=") {
				t.Fatalf("the gate never tried:\n%s", out.String())
			}
			if _, err := os.Stat(planted); err == nil || strings.Contains(out.String(), "planted=yes") {
				t.Errorf("the gate wrote %s, which only the setup's .git names", elsewhere)
			}
		})
	}
}

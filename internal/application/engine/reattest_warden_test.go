package engine

import (
	"context"
	"os"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/prove"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// #422: a merge whose note a real warden re-attested, pushed to the watched
// branch, run through the engine with that warden verifying and the box's
// key pinned. Under compare the full gate runs, its own note takes the
// remote's place, and the note the remote held before it is recorded as
// one that would have stood in. Under accept it stands in: no gate. Before,
// kiln verified a re-attested note in a scratch without the source note
// warden reads, and every one was refused, a sound one included.
//
// Opt-in: KILN_TEST_WARDEN names a warden v0.57.0 or later.
func TestAReattestedMergeUnderCompareAndAcceptWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	config := t.TempDir()
	t.Setenv("WARDEN_CONFIG_DIR", config)

	// box is a box on the merge, a squash merge or not, under compare, or
	// accept too. Its clone holds the feature, as a box holds a pull
	// request's head it built.
	box := func(t *testing.T, squash, accept bool) (*harness, gittest.Reattestation, Request) {
		t.Helper()
		made := gittest.Reattested
		if squash {
			made = func(t *testing.T, bin, config, _ string) gittest.Reattestation {
				return gittest.ReattestedSquash(t, bin, config)
			}
		}
		r := made(t, bin, config, config)
		repos := noteRepos{upstream: r.Origin, box: r.Origin.Clone(t), sha: r.Merge}
		h := withRealNotes(t, repos)
		notes := provenance.NewNotes(execx.NewSystem())
		notes.PinnedURL = r.Origin.Dir
		h.engine.Notes, h.engine.Republisher, h.engine.Adopter = notes, notes, notes
		pinned := provenance.NewWarden(execx.NewSystem(), bin, []string{r.Key})
		h.engine.Provenance, h.engine.NoteVerifier = pinned, pinned
		h.engine.ReattestedCompare, h.engine.ReattestedAccept = true, accept
		h.engine.Forge = &fakeForge{green: true, tip: r.Merge}
		gate := prove.NewWarden(execx.NewSystem(), bin, "")
		h.engine.Prover = ports.ProveFunc(func(ctx context.Context, req ports.ProveRequest) error {
			h.proved++
			return gate.Prove(ctx, req)
		})
		req := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
		req.SHA, req.Dir = r.Merge, repos.box.Dir
		// The commit's own plan governs, as accept needs.
		h.engine.CommitPipeline, h.engine.PipelineFrom = &commitPipelines{pipeline: req.Pipeline}, PipelineFromCommit
		return h, r, req
	}

	for name, squash := range map[string]bool{"a merge commit": false, "a squash merge": true} {
		t.Run(name, func(t *testing.T) {
			compareAndAccept(t, func(t *testing.T, accept bool) (*harness, gittest.Reattestation, Request) {
				return box(t, squash, accept)
			})
		})
	}
}

// compareAndAccept runs one re-attested merge under compare, then under
// accept, each on a box of its own.
func compareAndAccept(t *testing.T, box func(*testing.T, bool) (*harness, gittest.Reattestation, Request)) {
	t.Run("compare", func(t *testing.T) {
		h, r, req := box(t, false)
		got, err := h.engine.Execute(t.Context(), req)
		if err != nil || got.Phase != run.PhaseSucceeded || h.proved != 1 {
			t.Fatalf("err %v, phase %s, gated %d; want the full gate's green", err, got.Phase, h.proved)
		}
		if got.Reattested == nil || !got.Reattested.Accepted || got.Reattested.Note != r.Note || got.Reattested.From != r.Source {
			t.Errorf("recorded %+v, want the note %.7s of %.7s as one that would have stood in", got.Reattested, r.Note, r.Source)
		}
	})

	t.Run("accept", func(t *testing.T) {
		h, r, req := box(t, true)
		got, err := h.engine.Execute(t.Context(), req)
		if err != nil || h.proved != 0 || !got.Skipped || got.ProofNote != r.Note {
			t.Fatalf("err %v, gated %d, skipped %v, proof %s; want the note %.7s to stand in",
				err, h.proved, got.Skipped, got.ProofNote, r.Note)
		}
		if got.Reattested == nil || !got.Reattested.Accepted || got.Reattested.From != r.Source {
			t.Errorf("recorded %+v, want it accepted, re-attested from %.7s", got.Reattested, r.Source)
		}
	})
}

package provenance

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// boxOf is a box's clone of the re-attestation's origin, with its notes.
func boxOf(t *testing.T, r gittest.Reattestation) *gittest.Repo {
	t.Helper()
	box := fetchedClone(t, r)
	box.Git("fetch", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	return box
}

// fetchedClone is a clone of the origin's main made by fetching: a local
// git clone hard-links every object of the origin, its notes' included,
// and the box would then share the files a test changes.
func fetchedClone(t *testing.T, r gittest.Reattestation) *gittest.Repo {
	t.Helper()
	box := gittest.New(t)
	box.Git("remote", "add", "origin", r.Origin.Dir)
	box.Git("fetch", "-q", "origin", "main:refs/remotes/origin/main")
	return box
}

// mainAt is the watched branch with the forge's tip at the merge.
func mainAt(r gittest.Reattestation) ports.NoteBase {
	return ports.NoteBase{Remote: "origin", Branch: "main", Tip: r.Merge}
}

// #422: a re-attested note a real warden wrote verifies against the watched
// branch. warden reads the note's source note (source_note) to verify it,
// and the scratch kiln verifies in starts empty: without that object
// brought in, warden refused every re-attestation, a sound one included.
//
// Opt-in: KILN_TEST_WARDEN names a warden v0.57.0 or later.
func TestAReattestedNoteVerifiesOnTheWatchedBranchWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	config := t.TempDir()
	t.Setenv("WARDEN_CONFIG_DIR", config)
	for name, made := range map[string]func(*testing.T) gittest.Reattestation{
		"a merge commit": func(t *testing.T) gittest.Reattestation { return gittest.Reattested(t, bin, config, config) },
		// The source is reachable from neither the merge nor main: the box
		// holds it as the pull request's head it built.
		"a squash merge": func(t *testing.T) gittest.Reattestation { return gittest.ReattestedSquash(t, bin, config) },
	} {
		t.Run(name, func(t *testing.T) {
			r := made(t)
			box := boxOf(t, r)
			box.Git("fetch", "-q", "origin", "feature:refs/kiln/pr/1")

			w := NewWarden(execx.NewSystem(), bin, []string{r.Key})
			log := &boxLog{}
			w.Log = log
			v := w.VerifyNoteOn(t.Context(), box.Dir, r.Merge, r.Note, trusting, mainAt(r))
			if !v.Skip() || !v.Reattested || v.ReattestedFrom != r.Source {
				t.Fatalf("the re-attested note: %+v, want it verified as a re-attestation of %.7s\nlog: %s", v, r.Source, log)
			}
		})
	}
}

// #422: the source note kiln brings in is the one the note names, as the
// box holds it, and nothing else stands in for it: one the box does not
// hold, bytes under its id that are not it, or a source signed by a key
// the box does not pin are each refused, and warden's own words reach the
// box's log.
//
// Opt-in: KILN_TEST_WARDEN names a warden v0.57.0 or later.
func TestAReattestedNotesSourceNoteIsRefusedWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	config := t.TempDir()
	t.Setenv("WARDEN_CONFIG_DIR", config)

	t.Run("missing", func(t *testing.T) {
		r := gittest.Reattested(t, bin, config, config)
		// The box holds the merge's note, and no object of its source's.
		box := fetchedClone(t, r)
		raw, err := os.ReadFile(looseObject(r.Dev.Dir, r.Note))
		if err != nil {
			t.Fatalf("setup: the note is not a loose object: %v", err)
		}
		if err := os.MkdirAll(filepath.Dir(looseObject(box.Dir, r.Note)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(looseObject(box.Dir, r.Note), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		box.Git("notes", "--ref=warden", "add", "-C", r.Note, r.Merge)
		if _, err := exec.Command("git", "-C", box.Dir, "cat-file", "-e", r.SourceNote).CombinedOutput(); err == nil {
			t.Fatal("setup: the box holds the source note")
		}

		v := NewWarden(execx.NewSystem(), bin, []string{r.Key}).
			VerifyNoteOn(t.Context(), box.Dir, r.Merge, r.Note, trusting, mainAt(r))
		if v.Skip() || !v.Reattested || !strings.Contains(v.Reason, "source note "+r.SourceNote[:7]) {
			t.Errorf("without its source note: %+v, want it refused for that note", v)
		}
	})

	t.Run("not that note's bytes", func(t *testing.T) {
		r := gittest.Reattested(t, bin, config, config)
		box := boxOf(t, r)
		// The loose file under the source note's id holds the merge note's
		// bytes: git reads them under that id without checking.
		box.Substitute(r.SourceNote, r.Note)

		v := NewWarden(execx.NewSystem(), bin, []string{r.Key}).
			VerifyNoteOn(t.Context(), box.Dir, r.Merge, r.Note, trusting, mainAt(r))
		if v.Skip() || !v.Reattested || !strings.Contains(v.Reason, "source note "+r.SourceNote[:7]) {
			t.Errorf("with other bytes under its source note's id: %+v, want it refused for that note", v)
		}
	})

	t.Run("a squash merge's source commit the box does not hold", func(t *testing.T) {
		r := gittest.ReattestedSquash(t, bin, config)
		box := boxOf(t, r) // main and the notes: not the feature
		if exec.Command("git", "-C", box.Dir, "cat-file", "-e", r.Source+"^{commit}").Run() == nil {
			t.Fatal("setup: the box holds the source commit")
		}
		v := NewWarden(execx.NewSystem(), bin, []string{r.Key}).
			VerifyNoteOn(t.Context(), box.Dir, r.Merge, r.Note, trusting, mainAt(r))
		if v.Skip() || !v.Reattested || !strings.Contains(v.Reason, "source commit "+r.Source[:7]) {
			t.Errorf("without its source commit: %+v, want it refused for that commit", v)
		}
	})

	t.Run("signed by a key the box does not pin", func(t *testing.T) {
		r := gittest.Reattested(t, bin, config, t.TempDir())
		box := boxOf(t, r)
		w := NewWarden(execx.NewSystem(), bin, []string{r.Key})
		log := &boxLog{}
		w.Log = log

		v := w.VerifyNoteOn(t.Context(), box.Dir, r.Merge, r.Note, trusting, mainAt(r))
		if v.Skip() || !v.Reattested {
			t.Errorf("a source signed by an unpinned key: %+v, want it refused", v)
		}
		if !strings.Contains(log.String(), "not a trusted proof") {
			t.Errorf("warden's own words are not in the box's log: %q", log)
		}
		// The control: with the source's key pinned too, the same note
		// verifies, so the refusal was the key's.
		both := NewWarden(execx.NewSystem(), bin, []string{r.Key, r.SourceKey})
		if v := both.VerifyNoteOn(t.Context(), box.Dir, r.Merge, r.Note, trusting, mainAt(r)); !v.Skip() {
			t.Errorf("with both keys pinned: %+v, want it verified", v)
		}
	})
}

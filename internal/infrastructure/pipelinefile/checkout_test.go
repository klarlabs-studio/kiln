package pipelinefile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// A box checkout two commits behind its origin/main: the shape every box
// had on 2026-12-16 (#218).
func laggingBox(t *testing.T) (box *gittest.Repo, tip string) {
	t.Helper()
	upstream := gittest.New(t)
	upstream.Commit("first", config.FileName, minimal)
	box = upstream.Clone(t)
	upstream.Commit("second", "app.txt", "two\n")
	tip = upstream.Commit("third", config.FileName, strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "example/merged"))
	box.Git("fetch", "-q", "origin")
	return box, tip
}

// The working tree's file as it is at the moment of reading, not the
// committed one and not the one the process started with.
func TestCheckoutReadsTheWorkingTreeNow(t *testing.T) {
	box, _ := laggingBox(t)
	c := Checkout{Runner: execx.NewSystem()}

	got, err := c.Pipeline(t.Context(), box.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Pipeline.Publish[0].Image != "ghcr.io/klarlabs-studio/kiln" || got.Head != box.Head() {
		t.Errorf("read %q at %q, want the checkout's file at %s", got.Pipeline.Publish[0].Image, got.Head, box.Head())
	}

	box.Write(config.FileName, strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "example/edited"))
	got, err = c.Pipeline(t.Context(), box.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Pipeline.Publish[0].Image != "ghcr.io/example/edited" {
		t.Errorf("read %q after an edit, want the edited file", got.Pipeline.Publish[0].Image)
	}
}

// A named file wins over the checkout's, and a missing default file is the
// default pipeline, as at boot.
func TestCheckoutNamedAndMissingFiles(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")

	got, err := Checkout{Runner: execx.NewSystem()}.Pipeline(t.Context(), repo.Dir)
	if err != nil {
		t.Fatalf("a checkout without .kiln.yaml: %v", err)
	}
	if got.Pipeline.WantsPublish() {
		t.Error("the default pipeline publishes")
	}

	named := filepath.Join(t.TempDir(), "box.yaml")
	if err := os.WriteFile(named, []byte(strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "example/named")), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = Checkout{Runner: execx.NewSystem(), Path: named}.Pipeline(t.Context(), repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Pipeline.Publish[0].Image != "ghcr.io/example/named" {
		t.Errorf("read %q, want the named file", got.Pipeline.Publish[0].Image)
	}
}

func TestCheckoutOnRefAndBehind(t *testing.T) {
	box, tip := laggingBox(t)
	c := Checkout{Runner: execx.NewSystem()}

	n, err := c.Behind(t.Context(), box.Dir, "origin", "main")
	if err != nil || n != 2 {
		t.Errorf("Behind = (%d, %v), want 2", n, err)
	}
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", tip); err != nil || !on {
		t.Errorf("OnRef(tip) = (%v, %v), want true", on, err)
	}
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", box.Head()); err != nil || !on {
		t.Errorf("OnRef(an ancestor) = (%v, %v), want true", on, err)
	}

	side := box.Commit("local only", "side.txt", "x\n")
	if on, err := c.OnRef(t.Context(), box.Dir, "origin", "main", side); err != nil || on {
		t.Errorf("OnRef(a commit not on the ref) = (%v, %v), want false", on, err)
	}
	if _, err := c.OnRef(t.Context(), box.Dir, "origin", "nope", tip); err == nil {
		t.Error("an unknown ref answered instead of failing")
	}
	if _, err := c.Behind(t.Context(), box.Dir, "origin", "nope"); err == nil {
		t.Error("an unknown ref counted instead of failing")
	}
}

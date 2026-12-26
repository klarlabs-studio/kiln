package watch

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// tagsOffWithRelease is a box that does not build tags (watch.tags: false)
// for a pipeline that does something on a tag: its releases are built by
// hand, so a pushed tag waits for someone (#373).
func tagsOffWithRelease(t *testing.T) (*fixture, *bytes.Buffer) {
	t.Helper()
	f := newFixture(t)
	off := false
	f.watcher.Pipeline.Watch.Tags = &off
	f.watcher.Pipeline.On.Tag = []config.Step{config.StepProve}
	var logs bytes.Buffer
	f.watcher.Log = obsTo(&logs)
	return f, &logs
}

// #373: with tags off, a pushed tag the box would otherwise build is said,
// in the box log and in the state kiln status reads, with the command that
// builds it. Nothing is built.
func TestATagWaitingOnABoxWithTagsOffIsSaid(t *testing.T) {
	f, logs := tagsOffWithRelease(t)
	commit := f.upstream.Git("rev-parse", "HEAD")
	f.upstream.Tag("v1.0.0")

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range res.Discovered {
		if strings.HasPrefix(j.Ref, "refs/tags/") {
			t.Errorf("a tag was taken up with watch.tags off: %+v", j)
		}
	}
	want := "kiln run --event tag --ref refs/tags/v1.0.0 --sha " + strings.TrimSpace(commit)
	if !strings.Contains(logs.String(), "v1.0.0 is not built") || !strings.Contains(logs.String(), want) {
		t.Errorf("the box log does not say the tag waits, with the command %q:\n%s", want, logs.String())
	}
	got := readWaitingTags(t, f.local.Dir)
	if len(got.Tags) != 1 || got.Tags[0].Name != "refs/tags/v1.0.0" || got.Tags[0].SHA != strings.TrimSpace(commit) {
		t.Errorf("waiting tags = %+v, want v1.0.0 at %s", got.Tags, commit)
	}
}

// A tag the ledger shows built is not waiting.
func TestABuiltTagIsNotSaidToWait(t *testing.T) {
	f, logs := tagsOffWithRelease(t)
	f.upstream.Tag("v1.0.0")
	f.record(t, "v1.0.0", run.PhaseSucceeded)

	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "is not built") {
		t.Errorf("a built tag was said to wait:\n%s", logs.String())
	}
	if got := readWaitingTags(t, f.local.Dir); len(got.Tags) != 0 {
		t.Errorf("waiting tags = %+v, want none", got.Tags)
	}
}

// A box that builds tags, or a pipeline that does nothing on a tag, has no
// waiting tags to tell of.
func TestNoTagWaitsWhereTagsAreBuiltOrUnused(t *testing.T) {
	for name, setup := range map[string]func(*fixture){
		"tags on":         func(f *fixture) { f.watcher.Pipeline.Watch.Tags = nil },
		"nothing on tags": func(f *fixture) { f.watcher.Pipeline.On.Tag = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f, logs := tagsOffWithRelease(t)
			setup(f)
			f.upstream.Tag("v1.0.0")
			if _, err := f.watcher.Once(t.Context(), true); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(logs.String(), "is not built") {
				t.Errorf("a waiting tag was said:\n%s", logs.String())
			}
			if _, err := os.Stat(filepath.Join(f.local.Dir, WaitingTagsFile)); err == nil {
				t.Errorf("%s written", WaitingTagsFile)
			}
		})
	}
}

func readWaitingTags(t *testing.T, dir string) WaitingTags {
	t.Helper()
	var w WaitingTags
	raw, err := os.ReadFile(filepath.Join(dir, WaitingTagsFile))
	if err != nil {
		return w
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatalf("%s: %v", WaitingTagsFile, err)
	}
	return w
}

func obsTo(w *bytes.Buffer) ports.Logger { return obs.NewTo(w, "info") }

// Once the box builds tags again, the list of waiting tags goes: kiln
// status must not show a list no tick keeps up to date.
func TestTheWaitingListGoesWhenTagsAreTurnedOn(t *testing.T) {
	f, _ := tagsOffWithRelease(t)
	f.upstream.Tag("v1.0.0")
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if len(readWaitingTags(t, f.local.Dir).Tags) != 1 {
		t.Fatal("the tag was not listed with tags off")
	}
	f.watcher.Pipeline.Watch.Tags = nil
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.local.Dir, WaitingTagsFile)); err == nil {
		t.Errorf("%s left behind with tags on", WaitingTagsFile)
	}
}

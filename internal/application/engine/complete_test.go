package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// registry is what a tag's release already holds, by image, as the test
// sets it.
type registry struct {
	images    map[string]ports.PublishedImage
	err       error
	inspected []string
	// moved are the images whose tags no longer name the verified digest
	// at the end of the run.
	moved map[string]bool
	// checked are the images whose tags were checked again at the end.
	checked []string
}

func (g *registry) Inspect(_ context.Context, req ports.PublishRequest) (ports.PublishedImage, error) {
	g.inspected = append(g.inspected, req.Artifact.Image)
	if g.err != nil {
		return ports.PublishedImage{}, g.err
	}
	return g.images[req.Artifact.Image], nil
}

func (g *registry) Unchanged(_ context.Context, req ports.PublishRequest, digest string) error {
	g.checked = append(g.checked, req.Artifact.Image)
	if g.moved[req.Artifact.Image] {
		return errors.New("its tag now names another digest")
	}
	return nil
}

// fiveImages is a tag's plan of five images, img1 to img5.
func fiveImages(t *testing.T) Request {
	t.Helper()
	r := req(t, isolation.EventTag, false, "refs/tags/v1.2.3")
	first := r.Pipeline.Publish[0]
	r.Pipeline.Publish = nil
	for _, n := range []string{"img1", "img2", "img3", "img4", "img5"} {
		a := first
		a.Image = "ghcr.io/example/" + n
		r.Pipeline.Publish = append(r.Pipeline.Publish, a)
	}
	return r
}

// stoppedRelease is a release that stopped at its fourth image: three
// complete, the fourth pushed but never signed, the fifth never built.
func stoppedRelease() *registry {
	done := func(d string) ports.PublishedImage {
		return ports.PublishedImage{State: ports.ImageComplete, Digest: d, Tags: []string{"v1.2.3"}}
	}
	return &registry{images: map[string]ports.PublishedImage{
		"ghcr.io/example/img1": done("sha256:" + strings.Repeat("1", 64)),
		"ghcr.io/example/img2": done("sha256:" + strings.Repeat("2", 64)),
		"ghcr.io/example/img3": done("sha256:" + strings.Repeat("3", 64)),
		"ghcr.io/example/img4": {State: ports.ImageHalf, Digest: "sha256:" + strings.Repeat("4", 64), Why: "no signature"},
	}}
}

// img4Half is how the operator names the half image of stoppedRelease to
// replace: the image and the exact digest its tags name.
var img4Half = "ghcr.io/example/img4@sha256:" + strings.Repeat("4", 64)

// publishedImages records which images the run built and pushed.
func publishedImages(h *harness) *[]string {
	var names []string
	inner := h.engine.Publisher
	h.engine.Publisher = ports.PublishFunc(func(ctx context.Context, req ports.PublishRequest) (ports.PublishResult, error) {
		names = append(names, req.Artifact.Image)
		res, err := inner.Publish(ctx, req)
		res.Reference = req.Artifact.Image + "@" + res.Digest
		return res, err
	})
	return &names
}

// A tag's release that stopped halfway is looked at before anything is
// built (#374): an image found half published refuses the run, naming it
// and what it lacks, and nothing is built or pushed.
func TestAReleaseWithAHalfPublishedImageIsRefusedBeforeAnythingIsBuilt(t *testing.T) {
	h := newHarness(t)
	g := stoppedRelease()
	h.engine.Release = g
	built := publishedImages(h)

	rq := fiveImages(t)
	releasable(h, rq)
	r, err := h.engine.Execute(t.Context(), rq)
	if err == nil || !strings.Contains(err.Error(), "ghcr.io/example/img4") || !strings.Contains(err.Error(), "no signature") ||
		!strings.Contains(err.Error(), "--replace-unproven") {
		t.Fatalf("err = %v, want img4 named, what it lacks, and how to replace it", err)
	}
	if len(*built) != 0 {
		t.Errorf("built %v, want nothing", *built)
	}
	if r.Phase != run.PhaseFailed {
		t.Errorf("Phase = %s, want failed", r.Phase)
	}
}

// Completing it: the complete images are left as they are and recorded with
// their digests, the half one the operator named is rebuilt and the digest
// it replaced recorded, the absent one is built, and the reused tags are
// checked again at the end (#374).
func TestCompletingAReleaseLeavesPublishedDigestsUntouched(t *testing.T) {
	h := newHarness(t)
	g := stoppedRelease()
	h.engine.Release = g
	built := publishedImages(h)
	rq := fiveImages(t)
	rq.ReplaceUnproven = []string{img4Half}

	releasable(h, rq)
	r, err := h.engine.Execute(t.Context(), rq)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !slices.Equal(*built, []string{"ghcr.io/example/img4", "ghcr.io/example/img5"}) {
		t.Errorf("built %v, want img4 and img5 only", *built)
	}
	byImage := map[string]run.Artifact{}
	for _, a := range r.Artifacts {
		byImage[strings.SplitN(a.Reference, "@", 2)[0]] = a
	}
	for i, n := range []string{"img1", "img2", "img3"} {
		a := byImage["ghcr.io/example/"+n]
		want := "sha256:" + strings.Repeat(string(rune('1'+i)), 64)
		if !a.Reused || a.Digest != want || a.Reference != "ghcr.io/example/"+n+"@"+want {
			t.Errorf("%s recorded as %+v, want reused at %s", n, a, want)
		}
	}
	if a := byImage["ghcr.io/example/img4"]; a.Reused || a.Replaced != "sha256:"+strings.Repeat("4", 64) {
		t.Errorf("img4 recorded as %+v, want rebuilt, replacing the half digest", a)
	}
	if len(r.Artifacts) != 5 {
		t.Errorf("recorded %d artifacts, want all five", len(r.Artifacts))
	}
	if !slices.Equal(r.OperatorReplaceUnproven, []string{img4Half}) {
		t.Errorf("the run records --replace-unproven as %v, want %v as typed", r.OperatorReplaceUnproven, []string{img4Half})
	}
	if !slices.Equal(g.checked, []string{"ghcr.io/example/img1", "ghcr.io/example/img2", "ghcr.io/example/img3"}) {
		t.Errorf("checked again %v, want the three reused images", g.checked)
	}
}

// A reused tag that names another digest by the end of the run fails the
// run, naming it: someone pushed between the look and the finish (#374).
func TestAReusedTagMovedDuringTheRunFailsIt(t *testing.T) {
	h := newHarness(t)
	g := stoppedRelease()
	g.moved = map[string]bool{"ghcr.io/example/img2": true}
	h.engine.Release = g
	rq := fiveImages(t)
	rq.ReplaceUnproven = []string{img4Half}

	releasable(h, rq)
	r, err := h.engine.Execute(t.Context(), rq)
	if err == nil || !strings.Contains(err.Error(), "ghcr.io/example/img2") {
		t.Fatalf("err = %v, want img2 named", err)
	}
	if r.Phase != run.PhaseFailed {
		t.Errorf("Phase = %s, want failed", r.Phase)
	}
}

// A registry that cannot be read is no answer: the run fails before
// anything is built, never treating the images as absent.
func TestARegistryThatCannotBeReadPublishesNothing(t *testing.T) {
	h := newHarness(t)
	h.engine.Release = &registry{err: errors.New("registry unreachable")}
	built := publishedImages(h)

	rq := fiveImages(t)
	releasable(h, rq)
	if _, err := h.engine.Execute(t.Context(), rq); err == nil || !strings.Contains(err.Error(), "registry unreachable") {
		t.Fatalf("err = %v, want the registry's error", err)
	}
	if len(*built) != 0 {
		t.Errorf("built %v, want nothing", *built)
	}
}

// --replace-unproven acts only on an image found half in this run: naming a
// complete image does not rebuild it.
func TestReplaceUnprovenNeverRebuildsACompleteImage(t *testing.T) {
	h := newHarness(t)
	h.engine.Release = stoppedRelease()
	built := publishedImages(h)
	rq := fiveImages(t)
	rq.ReplaceUnproven = []string{"ghcr.io/example/img1@sha256:" + strings.Repeat("1", 64), img4Half}

	releasable(h, rq)
	if _, err := h.engine.Execute(t.Context(), rq); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if slices.Contains(*built, "ghcr.io/example/img1") {
		t.Errorf("built %v: a complete image was rebuilt", *built)
	}
}

// Only a tag's release is looked at: a push publishes as before.
func TestOnlyATagsReleaseIsLookedAt(t *testing.T) {
	h := newHarness(t)
	g := stoppedRelease()
	h.engine.Release = g
	rq := fiveImages(t)
	rq.Event, rq.Ref = isolation.EventPush, "refs/heads/main"

	releasable(h, rq)
	if _, err := h.engine.Execute(t.Context(), rq); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(g.inspected) != 0 {
		t.Errorf("inspected %v on a push, want nothing", g.inspected)
	}
}

var _ = config.KindImage

// A tag the release rule refuses (its commit not on the watched branch's
// first-parent history, ADR 0009) is never completed either: the registry
// is not read, nothing is built, and naming an image to replace changes
// nothing (#374 point 4 after point 1).
func TestATagThatMayNotBeReleasedIsNeverCompleted(t *testing.T) {
	h := newHarness(t)
	g := stoppedRelease()
	h.engine.Release = g
	built := publishedImages(h)

	rq := fiveImages(t)
	rq.ReplaceUnproven = []string{img4Half}
	releasable(h, rq)
	h.engine.Checkout = &boxCheckout{pipeline: rq.Pipeline, head: checkoutHead, onRef: false}

	_, err := h.engine.Execute(t.Context(), rq)
	if err == nil || !strings.Contains(err.Error(), "no release") {
		t.Fatalf("err = %v, want the tag refused as no release", err)
	}
	if len(g.inspected) != 0 {
		t.Errorf("read the registry for %v, for a tag that may not be released", g.inspected)
	}
	if len(*built) != 0 {
		t.Errorf("built %v, want nothing", *built)
	}
}

// --replace-unproven names the exact digest it replaces. Another digest
// (the registry moved since the operator looked), or an image this run does
// not find half, refuses the run before anything is built (#374).
func TestReplaceUnprovenReplacesOnlyTheDigestItNames(t *testing.T) {
	for name, flag := range map[string]string{
		"another digest":           "ghcr.io/example/img4@sha256:" + strings.Repeat("9", 64),
		"an image not found half":  "ghcr.io/example/img5@sha256:" + strings.Repeat("5", 64),
		"an image not in the plan": "ghcr.io/example/other@sha256:" + strings.Repeat("4", 64),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.engine.Release = stoppedRelease()
			built := publishedImages(h)
			rq := fiveImages(t)
			rq.ReplaceUnproven = []string{img4Half, flag}
			releasable(h, rq)
			_, err := h.engine.Execute(t.Context(), rq)
			if err == nil || !strings.Contains(err.Error(), flag) {
				t.Fatalf("err = %v, want the run refused, naming %s", err, flag)
			}
			if len(*built) != 0 {
				t.Errorf("built %v, want nothing", *built)
			}
		})
	}
}

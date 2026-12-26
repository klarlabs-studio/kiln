package config

import (
	"strings"
	"testing"
)

// A plan entry's digest is what a release's provenance records of the plan
// that built an image (#374): equal entries give one digest, and any change
// to what is built gives another.
func TestAPlanEntrysDigestChangesWithWhatItBuilds(t *testing.T) {
	base := func() Artifact {
		return Artifact{
			Kind: KindImage, Image: "ghcr.io/example/api", Tags: []Tag{TagSHA, TagSemver},
			Platforms: []string{"linux/amd64"}, Dockerfile: "Dockerfile", Context: ".",
			Args: map[string]string{"BIN": "api", "VERSION": "${kiln.version}"},
		}
	}
	d := base().EntryDigest()
	if !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+64 {
		t.Fatalf("EntryDigest = %q, want sha256:<64 hex>", d)
	}
	if again := base().EntryDigest(); again != d {
		t.Fatalf("one entry gave %s and %s", d, again)
	}
	for name, edit := range map[string]func(*Artifact){
		"dockerfile": func(a *Artifact) { a.Dockerfile = "Dockerfile.migrate" },
		"context":    func(a *Artifact) { a.Context = "./api" },
		"an arg":     func(a *Artifact) { a.Args["BIN"] = "runtime" },
		"platforms":  func(a *Artifact) { a.Platforms = append(a.Platforms, "linux/arm64") },
		"the image":  func(a *Artifact) { a.Image = "ghcr.io/example/web" },
		"the tags":   func(a *Artifact) { a.Tags = append(a.Tags, TagLatest) },
	} {
		a := base()
		edit(&a)
		if a.EntryDigest() == d {
			t.Errorf("changing %s kept the digest %s", name, d)
		}
	}
}

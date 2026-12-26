package arch

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The README's first example fetches its policy from the latest release,
// not from main, so the policy and the kiln a reader installs always come
// from one release (#388): a policy main has and the release cannot read
// never reaches a reader. So every release must publish that file, and list
// it in its signed checksum manifest.
func TestTheReadmeFetchesItsPolicyFromTheReleaseThatPublishesIt(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`curl -fsSLO (\S+)`).FindSubmatch(readme)
	if m == nil {
		t.Fatal("the README's first example downloads no policy")
	}
	url := string(m[1])
	const latest = "https://github.com/klarlabs-studio/kiln/releases/latest/download/"
	asset, ok := strings.CutPrefix(url, latest)
	if !ok || asset == "" || strings.Contains(asset, "/") {
		t.Fatalf("the README fetches its policy from %s, want the latest release (%s…)", url, latest)
	}
	if _, err := os.Stat("../../examples/" + asset); err != nil {
		t.Fatalf("examples/%s, which the README fetches, does not exist", asset)
	}

	raw, err := os.ReadFile("../../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Release struct {
			ExtraFiles []struct{ Glob string } `yaml:"extra_files"`
		} `yaml:"release"`
		Checksum struct {
			ExtraFiles []struct{ Glob string } `yaml:"extra_files"`
		} `yaml:"checksum"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	globs := func(files []struct{ Glob string }) []string {
		var out []string
		for _, f := range files {
			out = append(out, f.Glob)
		}
		return out
	}
	want := "./examples/" + asset
	if !slices.Contains(globs(cfg.Release.ExtraFiles), want) {
		t.Errorf("release.extra_files does not publish %s: %v", want, globs(cfg.Release.ExtraFiles))
	}
	if !slices.Contains(globs(cfg.Checksum.ExtraFiles), want) {
		t.Errorf("checksum.extra_files does not list %s in the signed manifest: %v", want, globs(cfg.Checksum.ExtraFiles))
	}
}

package arch

import (
	"os"
	"regexp"
	"testing"
)

// kiln ships two builds of the same source: the release binaries, which CI and
// the release workflow build with go.mod's toolchain, and the image, which the
// Dockerfile builds with whatever Go its build stage holds (the official golang
// images set GOTOOLCHAIN=local, so go.mod's toolchain line does not reach in).
//
// Dependabot bumps the two separately. Left alone, the image moves to a new Go
// release while every test still runs on the old one, and the published image
// is built by a compiler nothing tested. The minor versions must agree; the
// patch cannot be read off a tag, which is why the digest sits beside it.
func TestTheImageIsBuiltWithTheGoTheTestsRunOn(t *testing.T) {
	gomod := read(t, "../../go.mod")
	dockerfile := read(t, "../../Dockerfile")

	toolchain := regexp.MustCompile(`(?m)^toolchain go(\d+\.\d+)\.\d+$`).FindStringSubmatch(gomod)
	if toolchain == nil {
		t.Fatal("go.mod names no toolchain; CI would build with the go directive's .0 release")
	}
	image := regexp.MustCompile(`(?m)^FROM golang:(\d+\.\d+)[-@]`).FindStringSubmatch(dockerfile)
	if image == nil {
		t.Fatal("the Dockerfile's build stage is not a golang:<major.minor> image; " +
			"this test cannot tell which Go builds the image")
	}

	if toolchain[1] != image[1] {
		t.Fatalf("the image builds with Go %s, the tests run on Go %s (go.mod toolchain):\n"+
			"\tmove both together, or the published image is built by a compiler nothing tested",
			image[1], toolchain[1])
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

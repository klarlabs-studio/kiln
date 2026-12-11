package arch

import (
	"bufio"
	"os"
	"regexp"
	"testing"
)

// kiln's own release signature names the tag that produced it. An
// instruction that hardcodes one tag fails for every other release with an
// identity mismatch, which reads exactly like a forged artifact. README made
// that mistake once and fixed it with $VERSION; SECURITY.md kept it until
// #124. The instructions for verifying kiln's release take the version as a
// variable.
func TestReleaseVerificationDocsDoNotPinOneRelease(t *testing.T) {
	pinned := regexp.MustCompile(`klarlabs-studio/kiln/\.github/workflows/release\.yml@refs/tags/v[0-9]`)
	for _, path := range []string{"../../README.md", "../../SECURITY.md"} {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(f)
		for n := 1; scanner.Scan(); n++ {
			if pinned.MatchString(scanner.Text()) {
				t.Errorf("%s:%d pins kiln's release identity to one tag; use $VERSION", path, n)
			}
		}
		_ = f.Close()
	}
}

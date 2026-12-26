package arch

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Homebrew refuses a cask from a tap it doesn't trust, and trusts a cask
// named in full on the install line (#404). So every cask the README
// installs from the tap is named klarlabs-studio/tap/<name>, and no line
// taps first and installs by the short name.
func TestTheReadmeInstallsCasksByTheirFullName(t *testing.T) {
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	install := regexp.MustCompile(`brew install --cask ([^&#\n]+)`)
	found := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "brew tap ") {
			t.Errorf("the README taps before installing: %q", line)
		}
		m := install.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, cask := range strings.Fields(m[1]) {
			found++
			if !strings.HasPrefix(cask, "klarlabs-studio/tap/") {
				t.Errorf("cask %q installed by its short name: %q", cask, line)
			}
		}
	}
	if found == 0 {
		t.Fatal("the README installs no cask")
	}
}

package arch

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// CONTRIBUTING.md's architecture section names packages a contributor goes
// looking for. Each one exists (#123): the list once named
// internal/engine, internal/cli and four more that had moved under the
// layered tree, and nothing noticed. A brace list, such as
// internal/application/{engine,watch}, names each of its members.
func TestContributingNamesOnlyPackagesThatExist(t *testing.T) {
	raw, err := os.ReadFile("../../CONTRIBUTING.md")
	if err != nil {
		t.Fatal(err)
	}
	named := regexp.MustCompile("`(internal/[a-z0-9_/]*)(\\{[a-z0-9_,/]+\\})?/?`")
	matches := named.FindAllStringSubmatch(string(raw), -1)
	if len(matches) == 0 {
		t.Fatal("CONTRIBUTING.md names no internal package; the architecture section is gone")
	}
	for _, m := range matches {
		paths := []string{m[1]}
		if m[2] != "" {
			paths = nil
			for _, member := range strings.Split(strings.Trim(m[2], "{}"), ",") {
				paths = append(paths, m[1]+member)
			}
		}
		for _, p := range paths {
			if info, err := os.Stat(filepath.Join("../..", p)); err != nil || !info.IsDir() {
				t.Errorf("CONTRIBUTING.md names %s, which is not a package directory", p)
			}
		}
	}
}

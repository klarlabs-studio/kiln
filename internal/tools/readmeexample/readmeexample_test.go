package main

import (
	"os"
	"strings"
	"testing"
)

const readme = "# kiln\n\n## Start here: verify something\n\nIntro.\n\n```bash\nbrew install x\n\nkiln verify --policy p.yaml \\\n  img@sha256:abc\n```\n\n```\n  skip     signature    not required by the policy\n  unknown  source gate  not checked: … carries no source verdict …\n\nchain verified, with unchecked links above\n```\n\n## Install\n\n```bash\nnot this\n```\n"

// The commands are the first bash block of "Start here", as written.
func TestTheCommandsAreTheFirstExample(t *testing.T) {
	cmds, want, err := example(readme)
	if err != nil {
		t.Fatal(err)
	}
	if cmds != "brew install x\n\nkiln verify --policy p.yaml \\\n  img@sha256:abc\n" {
		t.Errorf("commands = %q", cmds)
	}
	if len(want) != 3 || !strings.HasPrefix(want[0], "  skip") || want[2] != "chain verified, with unchecked links above" {
		t.Errorf("expected lines = %q", want)
	}
}

// The real output must show every line the README shows, in order; "…"
// stands for any text, and lines the README leaves out (the policy summary,
// the reference) are allowed.
func TestTheOutputMustShowEveryLineTheReadmeShows(t *testing.T) {
	_, want, err := example(readme)
	if err != nil {
		t.Fatal(err)
	}
	real := "policy requires:\n  - x\n\nimg@sha256:abc\n\n  skip     signature    not required by the policy\n" +
		"  unknown  source gate  not checked: https://example/wf.yml carries no source verdict kiln can read; more\n\nchain verified, with unchecked links above\n"
	if missing := compare(want, real); len(missing) != 0 {
		t.Fatalf("the real output was refused: missing %q", missing)
	}
	if missing := compare([]string{"  x  require one …"}, "  x  require one, or pass --dir\n"); len(missing) != 0 {
		t.Errorf("an ellipsis written after a space did not match a comma: missing %q", missing)
	}
	for name, out := range map[string]string{
		"a link changed":   strings.Replace(real, "  skip     signature    not required", "  FAIL     signature    no matching", 1),
		"a line missing":   strings.Replace(real, "chain verified, with unchecked links above\n", "", 1),
		"the order turned": "chain verified, with unchecked links above\n" + strings.Replace(real, "chain verified, with unchecked links above\n", "", 1),
	} {
		if len(compare(want, out)) == 0 {
			t.Errorf("%s: the output was accepted", name)
		}
	}
}

// A README without the section, or without its two blocks, is an error,
// never an empty check that passes.
func TestAReadmeWithoutTheExampleIsAnError(t *testing.T) {
	for _, body := range []string{"# kiln\n", strings.Replace(readme, "```\n  skip", "  skip", 1)} {
		if _, _, err := example(body); err == nil {
			t.Errorf("no error for %q", body)
		}
	}
}

// kiln's own README has the example, and its shown signature line is the
// one kiln prints for a policy with provenanceOnly.
func TestKilnsReadmeHasTheExample(t *testing.T) {
	body, err := os.ReadFile("../../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	cmds, want, err := example(string(body))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmds, "kiln verify --policy policy.github-actions.example.yaml") {
		t.Errorf("the first example no longer runs kiln verify on the GitHub example policy:\n%s", cmds)
	}
	if len(want) == 0 {
		t.Error("the README shows no output for its first example")
	}
}

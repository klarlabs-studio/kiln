package boot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
)

// fakeWardenHelp is what warden#465 prints for verify -h, in part: the
// proof keys, --exclude and both pins.
const fakeWardenHelp = `  -exclude string
    	with --proof-key tree or equivalent: commits not to lend
  -proof-key string
    	commit: the commit's own note; tree: also accept ...; equivalent: also accept ...
  -push-base string
    	with --proof-key tree: the commit the push diff is measured from
  -trusted-anchor string
    	with --proof-key tree or equivalent: the reviewed commit reuse is judged against
`

// Both proof keys a box opts into are pinned to the watched branch on the
// remote boot pinned (#269): each verify names its tip there as
// --trusted-anchor, never what the clone's refs say.
func TestTheProofKeysArePinnedToTheBootsRemote(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	box := upstream.Clone(t)
	tip := upstream.Commit("second", "app.txt", "two\n")
	box.Git("fetch", "-q", "origin")
	// The clone's origin/main, as an untrusted run left it.
	box.Git("update-ref", "refs/remotes/origin/main", box.Git("rev-parse", tip+"^"))

	calls := filepath.Join(t.TempDir(), "calls")
	warden := filepath.Join(t.TempDir(), "warden")
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = \"-h\" ]; then cat >&2 <<'EOF'\n" + fakeWardenHelp + "EOF\nexit 2; fi\n" +
		"echo \"$*\" >> " + calls + "\necho '{}'\n"
	if err := os.WriteFile(warden, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e := env(t)
	e.Warden = warden
	e.ProofKey = "tree,equivalent"
	e.TrustedKeys = []string{"KEY1"}
	e.RemoteURL = upstream.Dir
	deps := build(t, box.Dir, e)
	if deps.Engine.TreeProofs == nil || deps.Engine.EquivalentProofs == nil {
		t.Fatalf("proof keys not wired: tree %v, equivalent %v", deps.Engine.TreeProofs, deps.Engine.EquivalentProofs)
	}

	head := box.Head()
	deps.Engine.TreeProofs.Verify(t.Context(), box.Dir, head, "kiln-runner-v1:sha256:x", nil, "", "origin", "main", "")
	deps.Engine.EquivalentProofs.Verify(t.Context(), box.Dir, head, nil, "", "origin", "main")

	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("warden was never asked to verify: %v", err)
	}
	var lines []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, "verify ") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("verifies: %q, want one per key", lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "--trusted-anchor "+tip) {
			t.Errorf("a verify not pinned to the remote's tip %s: %s", tip[:7], line)
		}
	}
}

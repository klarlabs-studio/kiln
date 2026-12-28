package gittest

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Reattestation is a merge on an origin's main whose note a real warden
// re-attested from the feature commit it merged, the way a box finds one:
// the feature gated by warden (--proof-key tree) with a commit-scoped step,
// the merge pushed, then `warden reattest` re-running that step on it, and
// both notes pushed to the origin.
type Reattestation struct {
	// Origin is the remote; Dev the clone the gate and the re-attestation
	// ran in.
	Origin, Dev *Repo
	// Merge is the re-attested commit and Note its note's object id; Source
	// is the feature commit it re-attests, and SourceNote the note object
	// the re-attestation names as its source (warden's source_note).
	Merge, Note, Source, SourceNote string
	// Key is the fingerprint of the key that signed the re-attestation;
	// SourceKey that of the key that signed the source's gate.
	Key, SourceKey string
}

// ReattestRunner is the runner identity the gate and the re-attestation
// name (warden --runner).
const ReattestRunner = "kiln-runner-v1:sha256:reattest"

// Reattested builds a Reattestation with the warden binary bin. The source
// is gated under the warden configuration directory sourceConfig and
// re-attested under config: the same directory for one signer, two for a
// source signed by a key the box does not pin. With two, the repository's
// own .warden.yaml trusts both, as warden reattest needs to carry the
// source. The merge is a merge commit, whose second parent is the source.
// The caller sets GIT_CONFIG_GLOBAL and GIT_CONFIG_SYSTEM.
func Reattested(t *testing.T, bin, config, sourceConfig string) Reattestation {
	t.Helper()
	return reattested(t, bin, config, sourceConfig, false)
}

// ReattestedSquash is Reattested with the feature squash-merged: one
// commit on main with the feature's tree, from which the source is
// reachable from no branch but the feature's.
func ReattestedSquash(t *testing.T, bin, config string) Reattestation {
	t.Helper()
	return reattested(t, bin, config, config, true)
}

func reattested(t *testing.T, bin, config, sourceConfig string, squash bool) Reattestation {
	t.Helper()
	origin := New(t)
	origin.Git("config", "receive.denyCurrentBranch", "updateInstead")
	key := WardenKey(t, bin, config, origin.Dir)
	sourceKey := WardenKey(t, bin, sourceConfig, origin.Dir)
	trusted := ""
	if sourceKey != key {
		trusted = "trusted_keys: [\"" + sourceKey + "\", \"" + key + "\"]\n"
	}
	// git log reads the commit, so its step is commit-scoped: a
	// re-attestation re-runs it on the merge and names its source note.
	origin.Write(".warden.yaml", "steps: { pre_push: [lint] }\n"+
		"commands: { lint: \"git log -1\" }\nrules: []\n"+trusted)
	origin.Commit("base", "app.txt", "base\n")

	dev := origin.Clone(t)
	dev.Git("checkout", "-q", "-b", "feature")
	source := dev.Commit("the feature", "feature.txt", "feature\n")
	Warden(t, bin, sourceConfig, dev.Dir, "run", "pre-push", "--attest-only", "--proof-key", "tree", "--runner", ReattestRunner)
	dev.Git("checkout", "-q", "main")
	if squash {
		dev.Git("merge", "-q", "--squash", "feature")
		dev.Git("commit", "-q", "-m", "the feature, squashed")
	} else {
		dev.Git("merge", "-q", "--no-ff", "-m", "merge the feature", "feature")
	}
	merge := dev.Head()
	dev.Git("push", "-q", "origin", "main", "feature")
	Warden(t, bin, config, dev.Dir, "reattest", "--commit", merge, "--runner", ReattestRunner)
	dev.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")

	note := dev.Git("notes", "--ref=warden", "list", merge)
	var body struct {
		From       string `json:"reattested_from"`
		SourceNote string `json:"source_note"`
	}
	if err := json.Unmarshal([]byte(dev.Git("cat-file", "-p", note)), &body); err != nil {
		t.Fatalf("the re-attested note is not JSON: %v", err)
	}
	if body.From != source || body.SourceNote == "" {
		t.Fatalf("warden re-attested %.7s from %q with source note %q, want %.7s with one", merge, body.From, body.SourceNote, source)
	}
	return Reattestation{
		Origin: origin, Dev: dev, Merge: merge, Note: note, Source: source, SourceNote: body.SourceNote,
		Key: key, SourceKey: sourceKey,
	}
}

// Warden runs bin with args in dir under the warden configuration
// directory config, and fails the test if it fails.
func Warden(t *testing.T, bin, config, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "WARDEN_CONFIG_DIR="+config,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("warden %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// WardenKey is the fingerprint of the key warden signs with under config,
// asked in the repository at dir.
func WardenKey(t *testing.T, bin, config, dir string) string {
	t.Helper()
	for _, line := range strings.Split(Warden(t, bin, config, dir, "key", "show"), "\n") {
		if fp, ok := strings.CutPrefix(strings.TrimSpace(line), "fingerprint:"); ok {
			return strings.TrimSpace(fp)
		}
	}
	t.Fatal("warden key show named no fingerprint")
	return ""
}

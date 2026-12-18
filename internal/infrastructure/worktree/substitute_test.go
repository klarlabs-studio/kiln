package worktree

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // git's own object and file checksums
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// #241: git does not check an object's hash when it reads it, and an
// untrusted run on macOS can write the clone's .git/objects. A loose file, a
// pack whose .idx points an id at another object, or a commit-graph naming
// another tree then makes a plain checkout write content the commit never
// had. A trusted run's checkout must be the commit's own, or refuse.

// substituted is a repository whose commit sha's app.txt reads "planted"
// to a plain git, after plant.
type substitution struct {
	plant func(t *testing.T, dir, sha, evilBlob, evilTree string)
	// check is how a plain git shows the plant took; SHA stands for the
	// commit.
	check []string
}

func TestASubstitutedObjectNeverReachesATrustedCheckout(t *testing.T) {
	for name, sub := range map[string]substitution{
		"a loose blob": {
			plant: func(t *testing.T, dir, sha, evilBlob, _ string) {
				copyLoose(t, dir, evilBlob, plain(t, dir, "", "rev-parse", sha+":app.txt"))
			},
			check: []string{"show", "SHA:app.txt"},
		},
		"a pack whose .idx points the blob at another object": {
			plant: func(t *testing.T, dir, sha, evilBlob, _ string) {
				plain(t, dir, "", "repack", "-a", "-d", "-q")
				lieInIndex(t, dir, plain(t, dir, "", "rev-parse", sha+":app.txt"), evilBlob)
			},
			check: []string{"cat-file", "-p", "SHA:app.txt"},
		},
		"a commit-graph naming another tree": {
			plant: func(t *testing.T, dir, sha, _, evilTree string) {
				plain(t, dir, "", "commit-graph", "write", "--reachable")
				forgeGraph(t, dir, plain(t, dir, "", "rev-parse", sha+"^{tree}"), evilTree)
			},
			check: []string{"log", "-1", "--format=%T", "SHA"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			repo.Commit("first", "app.txt", "first\n")
			sha := repo.Commit("second", "app.txt", "the commit's own\n")
			// The planted objects are reachable from a ref, as a run's own
			// commit would be, so a repack keeps them.
			evilBlob := plain(t, repo.Dir, "planted\n", "hash-object", "-w", "--stdin")
			evilTree := plain(t, repo.Dir, "100644 blob "+evilBlob+"\tapp.txt\n", "mktree")
			plain(t, repo.Dir, "", "update-ref", "refs/planted", plain(t, repo.Dir, "", "commit-tree", evilTree, "-m", "planted"))

			sub.plant(t, repo.Dir, sha, evilBlob, evilTree)
			args := make([]string, len(sub.check))
			for i, a := range sub.check {
				args[i] = strings.ReplaceAll(a, "SHA", sha)
			}
			if got := plain(t, repo.Dir, "", args...); got != "planted" && got != evilTree {
				t.Fatalf("the plant did not take: a plain git %v reads %q", args, got)
			}

			tree, err := Add(t.Context(), execx.NewSystem(), repo.Dir, sha)
			if err != nil {
				return // refused: nothing substituted was built
			}
			defer func() { _ = tree.Close(t.Context()) }()
			got, err := os.ReadFile(filepath.Join(tree.Path, "app.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "the commit's own\n" {
				t.Errorf("the trusted checkout holds %q, not the commit's own content", got)
			}
		})
	}
}

// Every git kiln starts ignores a planted commit-graph: kiln's own reads of
// a commit's tree (the proof key, a signing key's blob) are the commit's.
func TestKilnsGitIgnoresAPlantedCommitGraph(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "first\n")
	sha := repo.Commit("second", "app.txt", "the commit's own\n")
	real := plain(t, repo.Dir, "", "rev-parse", sha+"^{tree}")
	evilBlob := plain(t, repo.Dir, "planted\n", "hash-object", "-w", "--stdin")
	evilTree := plain(t, repo.Dir, "100644 blob "+evilBlob+"\tapp.txt\n", "mktree")
	plain(t, repo.Dir, "", "commit-graph", "write", "--reachable")
	forgeGraph(t, repo.Dir, real, evilTree)
	if got := plain(t, repo.Dir, "", "log", "-1", "--format=%T", sha); got != evilTree {
		t.Fatalf("the forged graph did not take: %s", got)
	}
	if got := strings.TrimSpace(hardened(t, repo.Dir, "log", "-1", "--format=%T", sha)); got != real {
		t.Errorf("kiln's git read the tree %s from the planted graph, want the commit's %s", got, real)
	}
}

// copyLoose overwrites the loose file of id with the loose file of from.
func copyLoose(t *testing.T, dir, from, id string) {
	t.Helper()
	path := func(id string) string { return filepath.Join(dir, ".git", "objects", id[:2], id[2:]) }
	raw, err := os.ReadFile(path(from))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path(id), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path(id), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// lieInIndex makes the pack's .idx send id to the offset of other's object,
// with a valid checksum, as an attacker writing the file would.
func lieInIndex(t *testing.T, dir, id, other string) {
	t.Helper()
	idxs, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*.idx"))
	if len(idxs) != 1 {
		t.Fatalf("fixture: %d packs", len(idxs))
	}
	// A reverse index maps pack order back to the .idx; drop it, as git
	// works without one.
	revs, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*.rev"))
	for _, r := range revs {
		_ = os.Remove(r)
	}
	raw, err := os.ReadFile(idxs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw[:4], []byte{0xff, 't', 'O', 'c'}) || binary.BigEndian.Uint32(raw[4:8]) != 2 {
		t.Fatal("fixture: not a version 2 .idx")
	}
	n := int(binary.BigEndian.Uint32(raw[8+255*4 : 8+256*4]))
	ids := 8 + 256*4
	offsets := ids + n*20 + n*4
	find := func(hexID string) int {
		want, _ := hex.DecodeString(hexID)
		for i := range n {
			if bytes.Equal(raw[ids+i*20:ids+i*20+20], want) {
				return i
			}
		}
		t.Fatalf("fixture: %s not in the pack", hexID)
		return -1
	}
	i, j := find(id), find(other)
	copy(raw[offsets+i*4:offsets+i*4+4], raw[offsets+j*4:offsets+j*4+4])
	sum := sha1.Sum(raw[:len(raw)-20]) //nolint:gosec // git's .idx checksum
	copy(raw[len(raw)-20:], sum[:])
	if err := os.Chmod(idxs[0], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idxs[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// forgeGraph rewrites the commit-graph so every commit with tree real names
// tree fake instead, with a valid checksum.
func forgeGraph(t *testing.T, dir, real, fake string) {
	t.Helper()
	path := filepath.Join(dir, ".git", "objects", "info", "commit-graph")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := hex.DecodeString(real)
	f, _ := hex.DecodeString(fake)
	if !bytes.Contains(raw, r) {
		t.Fatal("fixture: the graph does not name the tree")
	}
	raw = bytes.ReplaceAll(raw[:len(raw)-20], r, f)
	sum := sha1.Sum(raw) //nolint:gosec // git's file checksum
	raw = append(raw, sum[:]...)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

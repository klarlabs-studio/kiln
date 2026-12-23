package worktree

import (
	"bytes"
	"context"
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
	// missing is true when the checkout must refuse because the verified
	// store lacks the commit's own blob: index-pack filed the planted bytes
	// under their own id, and read-tree cannot find app.txt's. False when
	// the checkout must hold the commit's own content.
	missing bool
}

// checkouts are the two ways kiln checks a commit out: a worktree of the
// clone, and a repository of the run's own (#345). Every substitution runs
// against both, so the two cannot drift apart.
var checkouts = map[string]func(ctx context.Context, r execx.Runner, dir, sha string) (*Tree, error){
	"Add": Add,
	"AddPrivate": func(ctx context.Context, r execx.Runner, dir, sha string) (*Tree, error) {
		return AddPrivate(ctx, r, dir, sha, Filters{})
	},
}

func TestASubstitutedObjectNeverReachesATrustedCheckout(t *testing.T) {
	for checkout, add := range checkouts {
		t.Run(checkout, func(t *testing.T) { substitutionsAgainst(t, add) })
	}
}

func substitutionsAgainst(t *testing.T, add func(context.Context, execx.Runner, string, string) (*Tree, error)) {
	for name, sub := range map[string]substitution{
		"a loose blob": {
			plant: func(t *testing.T, dir, sha, evilBlob, _ string) {
				copyLoose(t, dir, evilBlob, plain(t, dir, "", "rev-parse", sha+":app.txt"))
			},
			check:   []string{"show", "SHA:app.txt"},
			missing: true,
		},
		"a self-consistent pack whose .idx names the planted blob as the commit's": {
			plant: func(t *testing.T, dir, sha, _, _ string) {
				forgePack(t, dir, plain(t, dir, "", "rev-parse", sha+":app.txt"), "planted\n")
			},
			check:   []string{"cat-file", "-p", "SHA:app.txt"},
			missing: true,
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

			own := plain(t, repo.Dir, "", "rev-parse", sha+":app.txt")
			sub.plant(t, repo.Dir, sha, evilBlob, evilTree)
			args := make([]string, len(sub.check))
			for i, a := range sub.check {
				args[i] = strings.ReplaceAll(a, "SHA", sha)
			}
			if got := plain(t, repo.Dir, "", args...); got != "planted" && got != evilTree {
				t.Fatalf("the plant did not take: a plain git %v reads %q", args, got)
			}

			tree, err := add(t.Context(), execx.NewSystem(), repo.Dir, sha)
			switch {
			case err != nil && sub.missing:
				// The step that refused: read-tree, on the commit's own
				// blob, absent from the verified store.
				if !strings.Contains(err.Error(), "read-tree") || !strings.Contains(err.Error(), own) {
					t.Errorf("refused, but not by read-tree missing %s: %v", own, err)
				}
				return
			case err != nil:
				t.Fatalf("refused a checkout that should hold the commit's own content: %v", err)
			case sub.missing:
				t.Error("checked out, though the verified store cannot hold the commit's own blob")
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

// forgePack plants a pack that is consistent in every byte git checks: it
// holds one object, a blob with content, and its .idx names that object
// target, with the fanout, the entry's CRC and both checksums valid. Only
// the id is a lie, and git never hashes what it reads. target's own loose
// object is removed, as a run that can write .git/objects can do: git 2.54
// reads a loose object before a packed one of the same id.
func forgePack(t *testing.T, dir, target, content string) {
	t.Helper()
	other := t.TempDir()
	plain(t, other, "", "init", "-q")
	blob := plain(t, other, content, "hash-object", "-w", "--stdin")
	packDir := filepath.Join(dir, ".git", "objects", "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := plain(t, other, blob+"\n", "-c", "pack.writeReverseIndex=false", "pack-objects", "-q", filepath.Join(packDir, "pack"))
	idx := filepath.Join(packDir, "pack-"+name+".idx")
	raw, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw[:4], []byte{0xff, 't', 'O', 'c'}) || binary.BigEndian.Uint32(raw[4:8]) != 2 ||
		binary.BigEndian.Uint32(raw[8+255*4:8+256*4]) != 1 {
		t.Fatal("fixture: not a version 2 .idx of one object")
	}
	id, _ := hex.DecodeString(target)
	for b := range 256 {
		n := uint32(0)
		if b >= int(id[0]) {
			n = 1
		}
		binary.BigEndian.PutUint32(raw[8+b*4:], n)
	}
	copy(raw[8+256*4:8+256*4+20], id)
	sum := sha1.Sum(raw[:len(raw)-20]) //nolint:gosec // git's .idx checksum
	copy(raw[len(raw)-20:], sum[:])
	if err := os.Chmod(idx, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idx, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(dir, ".git", "objects", target[:2], target[2:])
	if err := os.Remove(loose); err != nil && !os.IsNotExist(err) {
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

// An untrusted run can make the clone a partial clone whose promisor remote
// runs a command of its choosing (remote.<name>.uploadpack), and delete an
// object a trusted checkout needs: git would then fetch it lazily, running
// that command and taking whatever it sends. The checkout never fetches.
func TestACheckoutNeverFetchesAMissingObjectLazily(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "app.txt", "the commit's own\n")
	marker := filepath.Join(t.TempDir(), "fetched")
	hook := filepath.Join(t.TempDir(), "upload-pack.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\nexec git-upload-pack \"$@\"\n"), 0o700); err != nil { //nolint:gosec // the test's own script
		t.Fatal(err)
	}
	repo.Git("config", "extensions.partialClone", "origin")
	repo.Git("config", "remote.origin.url", repo.Dir)
	repo.Git("config", "remote.origin.promisor", "true")
	repo.Git("config", "remote.origin.uploadpack", hook)
	blob := repo.Git("rev-parse", sha+":app.txt")
	if err := os.Remove(filepath.Join(repo.Dir, ".git", "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}

	if tree, err := Add(t.Context(), execx.NewSystem(), repo.Dir, sha); err == nil {
		_ = tree.Close(t.Context())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the checkout fetched a missing object from the clone's promisor remote")
	}
}

package publish

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

func imageAt(name, dockerfile, context string) config.Artifact {
	return config.Artifact{Kind: config.KindImage, Image: name, Dockerfile: dockerfile, Context: context}
}

// Every image's Dockerfile and context are looked up in the tree of the
// commit being published (#374), not in the clone's files: a Dockerfile
// the commit no longer has fails the plan before the first image is
// published, and so does one only a later commit or an uncommitted file
// has. Every problem is named, not just the first.
func TestPlanCheckNamesWhatTheCommitLacks(t *testing.T) {
	repo := gittest.New(t)
	repo.Write("build/api.Dockerfile", "FROM scratch\n")
	repo.Write("web/index.html", "hi\n")
	repo.Write("build/with space.Dockerfile", "FROM scratch\n")
	// Links are followed within the commit's tree, as the build's worktree
	// resolves them; one that ends nowhere, outside, or in a loop is named.
	for link, target := range map[string]string{
		"linked.Dockerfile": "build/api.Dockerfile", "linkedweb": "web",
		"dangling.Dockerfile": "Dockerfile.gone", "out.Dockerfile": "../outside/Dockerfile",
		"loop.a": "loop.b", "loop.b": "loop.a", "filelink": "Dockerfile",
	} {
		if err := os.Symlink(target, filepath.Join(repo.Dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	sha := repo.Commit("base", "Dockerfile", "FROM scratch\n")
	repo.Commit("later", "Dockerfile.later", "FROM scratch\n")
	repo.Write("Dockerfile.untracked", "FROM scratch\n")
	check := PlanCheck{Runner: execx.NewSystem()}

	ok := []config.Artifact{
		imageAt("ghcr.io/example/root", "Dockerfile", "."),
		imageAt("ghcr.io/example/api", "build/api.Dockerfile", "web"),
		imageAt("ghcr.io/example/dotted", "./build/api.Dockerfile", "./web/"),
		imageAt("ghcr.io/example/updown", "build/../Dockerfile", "web/.."),
		imageAt("ghcr.io/example/spacedok", "build/with space.Dockerfile", "web"),
		imageAt("ghcr.io/example/linked", "linked.Dockerfile", "linkedweb"),
		{Kind: config.KindBinaries},
	}
	if err := check.CheckPlan(t.Context(), repo.Dir, sha, ok); err != nil {
		t.Fatalf("a plan the commit can build was refused: %v", err)
	}

	bad := append(slices.Clone(ok),
		imageAt("ghcr.io/example/migrate", "Dockerfile.migrate", "."),
		imageAt("ghcr.io/example/later", "Dockerfile.later", "."),
		imageAt("ghcr.io/example/untracked", "Dockerfile.untracked", "."),
		imageAt("ghcr.io/example/nocontext", "Dockerfile", "worker"),
		imageAt("ghcr.io/example/dirfile", "build", "."),
		imageAt("ghcr.io/example/filecontext", "Dockerfile", "Dockerfile"),
		imageAt("ghcr.io/example/outside", "../Dockerfile", "."),
		imageAt("ghcr.io/example/absolute", "/etc/Dockerfile", "."),
		imageAt("ghcr.io/example/climbs", "build/../../Dockerfile", "."),
		// git answers a miss as "<sha>:<path> missing": a path with a space
		// must not read as "<oid> <type> <size>".
		imageAt("ghcr.io/example/spaced", "Dockerfile blob", "."),
		imageAt("ghcr.io/example/spacedcontext", "Dockerfile", "web tree"),
		imageAt("ghcr.io/example/dangling", "dangling.Dockerfile", "."),
		imageAt("ghcr.io/example/outlink", "out.Dockerfile", "."),
		imageAt("ghcr.io/example/loop", "loop.a", "."),
		imageAt("ghcr.io/example/filelink", "Dockerfile", "filelink"),
	)
	err := check.CheckPlan(t.Context(), repo.Dir, sha, bad)
	if err == nil {
		t.Fatal("a plan the commit cannot build passed")
	}
	for _, want := range []string{
		"image ghcr.io/example/migrate: dockerfile Dockerfile.migrate is not a file in commit " + sha[:7],
		"image ghcr.io/example/later: dockerfile Dockerfile.later is not a file",
		"image ghcr.io/example/untracked: dockerfile Dockerfile.untracked is not a file",
		"image ghcr.io/example/nocontext: context worker is not a directory",
		"image ghcr.io/example/dirfile: dockerfile build is not a file",
		"image ghcr.io/example/filecontext: context Dockerfile is not a directory",
		"image ghcr.io/example/outside: dockerfile ../Dockerfile is outside the repository",
		"image ghcr.io/example/absolute: dockerfile /etc/Dockerfile is outside the repository",
		"image ghcr.io/example/climbs: dockerfile build/../../Dockerfile is outside the repository",
		"image ghcr.io/example/spaced: dockerfile Dockerfile blob is not a file",
		"image ghcr.io/example/spacedcontext: context web tree is not a directory",
		"image ghcr.io/example/dangling: dockerfile dangling.Dockerfile is a symbolic link to nothing in commit " + sha[:7],
		"image ghcr.io/example/outlink: dockerfile out.Dockerfile is a symbolic link out of the repository",
		"image ghcr.io/example/loop: dockerfile loop.a is a symbolic link loop",
		"image ghcr.io/example/filelink: context filelink is not a directory",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%v", want, err)
		}
	}
	for _, fine := range []string{"example/root", "example/api", "example/dotted", "example/updown", "example/spacedok", "example/linked"} {
		if strings.Contains(err.Error(), fine) {
			t.Errorf("the refusal names %s, which the commit can build:\n%v", fine, err)
		}
	}
}

// Only what git prints as an object id starts a find: a SHA-1 or SHA-256
// id, never the "<sha>:<path>" of a miss.
func TestIsObjectID(t *testing.T) {
	for in, want := range map[string]bool{
		strings.Repeat("a1", 20):                true,
		strings.Repeat("0f", 32):                true,
		strings.Repeat("a", 39):                 false,
		strings.Repeat("a", 41):                 false,
		strings.Repeat("A", 40):                 false,
		strings.Repeat("g", 40):                 false,
		strings.Repeat("a", 40) + ":Dockerfile": false,
	} {
		if got := isObjectID(in); got != want {
			t.Errorf("isObjectID(%q) = %v, want %v", in, got, want)
		}
	}
}

// git's answers are read by the sizes it announces: a link's target may
// hold a newline or a space, and an answer cut short or one too many is an
// error, never a find.
func TestReadBatchCheck(t *testing.T) {
	oid := strings.Repeat("ab", 20)
	got, err := readBatchCheck(oid+" blob 2\n"+
		"dangling 5\nx\ny z\n"+
		"abc:Dockerfile blob missing\n"+
		"symlink 6\n../a b\n"+
		oid+" tree 9\n", 5)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"blob", "dangling", "", "symlink", "tree"}; !slices.Equal(got, want) {
		t.Errorf("read %q, want %q", got, want)
	}
	for name, out := range map[string]string{
		"one answer short":     oid + " blob 2\n",
		"one answer too many":  oid + " blob 2\n" + oid + " blob 2\n" + oid + " blob 2\n",
		"a link cut short":     oid + " blob 2\nloop 10\nabc\n",
		"a size past its line": oid + " blob 2\nloop 2\nabc\n",
		"no closing newline":   oid + " blob 2\n" + oid + " blob 2",
	} {
		if got, err := readBatchCheck(out, 2); err == nil {
			t.Errorf("%s: read %q, want an error", name, got)
		}
	}
}

package publish

import (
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
	sha := repo.Commit("base", "Dockerfile", "FROM scratch\n")
	repo.Commit("later", "Dockerfile.later", "FROM scratch\n")
	repo.Write("Dockerfile.untracked", "FROM scratch\n")
	check := PlanCheck{Runner: execx.NewSystem()}

	ok := []config.Artifact{
		imageAt("ghcr.io/example/root", "Dockerfile", "."),
		imageAt("ghcr.io/example/api", "build/api.Dockerfile", "web"),
		imageAt("ghcr.io/example/dotted", "./build/api.Dockerfile", "./web/"),
		imageAt("ghcr.io/example/updown", "build/../Dockerfile", "web/.."),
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
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%v", want, err)
		}
	}
	for _, fine := range []string{"example/root", "example/api", "example/dotted", "example/updown"} {
		if strings.Contains(err.Error(), fine) {
			t.Errorf("the refusal names %s, which the commit can build:\n%v", fine, err)
		}
	}
}

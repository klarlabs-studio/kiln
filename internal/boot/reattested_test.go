package boot

import (
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"

	"go.klarlabs.de/kiln/internal/gittest"
)

// KILN_REATTESTED=compare wires the comparison, accept the comparison and
// the stand-in; unset or off, nothing.
func TestCompareIsWiredOnlyWhenSet(t *testing.T) {
	for _, tc := range []struct {
		value          string
		wired, accepts bool
	}{{"", false, false}, {"off", false, false}, {"compare", true, false}, {"accept", true, true}} {
		t.Run(tc.value, func(t *testing.T) {
			repo := gittest.New(t)
			repo.Commit("first", "app.txt", "one\n")
			repo.Write(".kiln.yaml", pipeline)
			e := env(t)
			e.Reattested = tc.value
			deps := build(t, repo.Dir, e)
			if got := deps.Engine.ReattestedCompare; got != tc.wired {
				t.Errorf("compare = %v, want %v", got, tc.wired)
			}
			if got := deps.Engine.ReattestedAccept; got != tc.accepts {
				t.Errorf("accept = %v, want %v", got, tc.accepts)
			}
		})
	}
}

// The forge accept asks is this box's own GitHub App, by its numeric id:
// with an id that is no number, or no App, nothing is asked and no note
// stands in.
func TestAcceptAsksTheForgeOnlyByANumericAppID(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want int64
	}{{"4242", 4242}, {"Iv1.client", 0}, {"", 0}} {
		t.Run(tc.id, func(t *testing.T) {
			if got := forgeAppID(tc.id); got != tc.want {
				t.Errorf("forgeAppID(%q) = %d, want %d", tc.id, got, tc.want)
			}
		})
	}
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	repo.Write(".kiln.yaml", pipeline)
	e := env(t)
	e.Reattested = "accept"
	if deps := build(t, repo.Dir, e); deps.Engine.Forge != nil {
		t.Errorf("forge %v without a GitHub App, want none", deps.Engine.Forge)
	}
}

// compare asks the forge as accept does, so its record says what accept
// would do: the same forge for both, none when off.
func TestCompareAndAcceptAskTheSameForge(t *testing.T) {
	gh := github.NewClient("tok", github.Repo{Owner: "o", Name: "r"}, obs.Discard())
	for mode, want := range map[envconfig.ReattestedMode]bool{
		envconfig.ReattestedOff: false, envconfig.ReattestedCompare: true, envconfig.ReattestedAccept: true,
	} {
		if got := reattestForge(mode, "4242", gh, nil) != nil; got != want {
			t.Errorf("%s: forge %v, want %v", mode, got, want)
		}
	}
	if reattestForge(envconfig.ReattestedAccept, "Iv1.client", gh, nil) != nil {
		t.Error("a forge for an App id that is no number")
	}
}

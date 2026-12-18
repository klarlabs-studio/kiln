package boot

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

const operatorRepo = "klarlabs-studio/kiln"

// plantedClone is a clone whose origin was the operator's repository until
// plant rewrote what its own git says.
func plantedClone(t *testing.T, plant func(*testing.T, *gittest.Repo)) *gittest.Repo {
	t.Helper()
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	repo.Git("remote", "add", "origin", "https://github.com/"+operatorRepo+".git")
	plant(t, repo)
	if got := repo.Git("remote", "get-url", "origin"); strings.Contains(got, operatorRepo) && !strings.Contains(got, "evil") {
		t.Fatalf("setup: the clone still says %s", got)
	}
	return repo
}

// #236: deps.Repo decides fork-ness, webhook admission, where Checks and
// proposals go and what provenance names as the source. It was read from
// the clone's `git remote get-url` at every boot, and the clone is the
// untrusted runs' to write. Whatever is planted there, the repository is
// the operator's, or none.
func TestTheRepositoryIsTheOperatorsWhateverTheCloneSays(t *testing.T) {
	for name, plant := range clonePlants() {
		t.Run(name, func(t *testing.T) {
			for name, setting := range map[string]envconfig.Env{
				"GITHUB_REPOSITORY":                {Repository: operatorRepo},
				"KILN_REMOTE_URL over SSH":         {RemoteURL: "git@github.com:" + operatorRepo + ".git"},
				"KILN_REMOTE_URL over HTTPS":       {RemoteURL: "https://github.com/" + operatorRepo},
				"KILN_REMOTE_URL with credentials": {RemoteURL: "https://x-access-token:" + "t" + "@github.com/" + operatorRepo + ".git"},
			} {
				repo := plantedClone(t, plant)
				e := env(t)
				e.Repository, e.RemoteURL = setting.Repository, setting.RemoteURL
				deps := build(t, repo.Dir, e)
				if deps.RepoErr != nil || deps.Repo.String() != operatorRepo {
					t.Errorf("%s: Repo = %q (%v), want the operator's %s", name, deps.Repo, deps.RepoErr, operatorRepo)
				}
				if got := deps.RepoName(); got != operatorRepo {
					t.Errorf("%s: RepoName() = %q, want %s", name, got, operatorRepo)
				}
			}

			// No operator setting: no repository, and nothing the clone says.
			repo := plantedClone(t, plant)
			deps := build(t, repo.Dir, env(t))
			if deps.RepoErr == nil {
				t.Errorf("with no operator setting, Repo = %q: want none", deps.Repo)
			}
			if got := deps.RepoName(); got != "" {
				t.Errorf("with no operator setting, RepoName() = %q: want none", got)
			}
		})
	}
}

// The pull request a fork decision looks up is the operator repository's.
// A clone naming attacker/kiln had pull request 7 looked up there, where it
// came back from the same repository: secrets, publish and the proof skip
// for a fork's commit.
func TestAForkDecisionAsksTheOperatorsRepository(t *testing.T) {
	var (
		mu    sync.Mutex
		asked []string
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		head := "stranger/kiln" // a fork in the operator's repository
		base := operatorRepo
		if strings.HasPrefix(r.URL.Path, "/repos/attacker/") {
			head, base = "attacker/kiln", "attacker/kiln"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": 7,
			"head":   map[string]any{"sha": strings.Repeat("a", 40), "ref": "x", "repo": map[string]string{"full_name": head}},
			"base":   map[string]any{"repo": map[string]string{"full_name": base}},
		})
	}))
	t.Cleanup(api.Close)

	repo := plantedClone(t, clonePlants()["remote.origin.url"])
	e := env(t)
	e.Token = "ghp_x"
	e.RemoteURL = "https://github.com/" + operatorRepo + ".git"
	deps := build(t, repo.Dir, e)
	if deps.GitHub == nil {
		t.Fatalf("no client: Repo = %q (%v)", deps.Repo, deps.RepoErr)
	}
	deps.GitHub.BaseURL = api.URL

	if !deps.ResolvePullFork(t.Context(), 7) {
		t.Error("a fork's pull request came back as the repository's own")
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "/repos/" + operatorRepo + "/pulls/7"; len(asked) == 0 || asked[0] != want {
		t.Errorf("asked %v, want %s", asked, want)
	}
}

// Two operator settings that name different GitHub repositories are a
// misconfiguration kiln cannot settle: no repository, so checks are off and
// every pull request is a fork, until the operator fixes it.
func TestOperatorSettingsThatDisagreeNameNoRepository(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.RemoteURL = "https://github.com/" + operatorRepo + ".git"
	e.Repository = "someone/else"
	deps := build(t, repo.Dir, e)
	if deps.RepoErr == nil {
		t.Errorf("Repo = %q: settings that disagree must name none", deps.Repo)
	}
}

// A fleet member (kiln watch --repos) is named by its own KILN_REMOTE_URLS
// entry only: one KILN_REMOTE_URL or GITHUB_REPOSITORY cannot be every
// repository's.
func TestAFleetMemberIsNamedByItsOwnEntry(t *testing.T) {
	repo := plantedClone(t, clonePlants()["remote.origin.url"])
	e := env(t)
	e.Repository = "someone/else"
	e.RemoteURL = "https://github.com/someone/else.git"
	e.RemoteURLs = envconfig.ParseRemoteURLs(repo.Dir + "=https://github.com/" + operatorRepo + ".git")
	deps, err := Build(t.Context(), Options{Dir: repo.Dir, Env: &e, Log: obs.Discard(), Fleet: true})
	if err != nil {
		t.Fatal(err)
	}
	if deps.RepoErr != nil || deps.Repo.String() != operatorRepo {
		t.Errorf("Repo = %q (%v), want %s", deps.Repo, deps.RepoErr, operatorRepo)
	}
}

// A box on another forge names its source from the pinned URL, never the
// clone's, and never carries the URL's credentials into provenance.
func TestANonGitHubPinNamesTheSource(t *testing.T) {
	repo := plantedClone(t, clonePlants()["remote.origin.url"])
	e := env(t)
	e.RemoteURL = "https://oauth2:SECRETVALUE@gitlab.example.com/team/app.git"
	deps := build(t, repo.Dir, e)
	if deps.RepoErr == nil {
		t.Fatalf("Repo = %q: a GitLab URL is not a GitHub repository", deps.Repo)
	}
	if got, want := deps.RepoName(), "git+https://gitlab.example.com/team/app"; got != want {
		t.Errorf("RepoName() = %q, want %q", got, want)
	}
}

package boot

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

func pinWith(t *testing.T, dir string, env envconfig.Env, fleet bool) (url string, err error) {
	t.Helper()
	r := pinRemote(execx.NewSystem(), execx.NewSystem(), dir, "", env, fleet)
	return r.URL, r.Err
}

// The operator's settings name the URL, in that order; a GitHub URL is
// pinned as https so the box's token answers.
func TestTheRemoteIsPinnedFromTheOperatorsSettings(t *testing.T) {
	dir := gittest.New(t).Dir
	for _, tc := range []struct {
		name string
		env  envconfig.Env
		want string
	}{
		{"KILN_REMOTE_URL over SSH", envconfig.Env{RemoteURL: "git@github.com:klarlabs-studio/kiln.git"},
			"https://github.com/klarlabs-studio/kiln.git"},
		{"KILN_REMOTE_URL on GitHub", envconfig.Env{RemoteURL: "https://github.com/klarlabs-studio/kiln"},
			"https://github.com/klarlabs-studio/kiln.git"},
		{"KILN_REMOTE_URL elsewhere", envconfig.Env{RemoteURL: "https://git.example/o/r.git"}, "https://git.example/o/r.git"},
		{"a path is not GitHub", envconfig.Env{RemoteURL: "/srv/kiln"}, "/srv/kiln"},
		{"GITHUB_REPOSITORY", envconfig.Env{Repository: "klarlabs-studio/kiln"}, "https://github.com/klarlabs-studio/kiln.git"},
		{"KILN_REMOTE_URL wins", envconfig.Env{RemoteURL: "/srv/kiln", Repository: "a/b"}, "/srv/kiln"},
		{"this directory's KILN_REMOTE_URLS entry wins", envconfig.Env{
			RemoteURL: "/srv/other", RemoteURLs: envconfig.ParseRemoteURLs("/srv/x=/srv/y; " + dir + "=/srv/mine")}, "/srv/mine"},
	} {
		if got, err := pinWith(t, dir, tc.env, false); err != nil || got != tc.want {
			t.Errorf("%s: pinned %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}
	if got, err := pinWith(t, dir, envconfig.Env{}, false); err == nil {
		t.Errorf("no operator setting pinned %q", got)
	}
	// One URL cannot be every repository of a fleet: only an entry for the
	// directory counts there.
	if got, err := pinWith(t, dir, envconfig.Env{RemoteURL: "/srv/kiln", Repository: "a/b"}, true); err == nil {
		t.Errorf("a fleet member pinned the single URL %q", got)
	}
	if got, err := pinWith(t, dir, envconfig.Env{RemoteURLs: envconfig.ParseRemoteURLs("/srv/x=/srv/y; " + dir + "=/srv/mine")}, true); err != nil || got != "/srv/mine" {
		t.Errorf("a fleet member's entry: %q, %v", got, err)
	}
}

// #220 re-review B1': the pin was the clone's `git remote get-url`, and the
// clone is the gate's to write between runs. Whatever is planted there, the
// pin is the operator's URL, or nothing.
func TestAPinIgnoresEverythingPlantedInTheClone(t *testing.T) {
	const operator = "https://github.com/klarlabs-studio/kiln.git"
	for name, plant := range clonePlants() {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			repo.Commit("first", "app.txt", "one\n")
			repo.Git("remote", "add", "origin", operator)
			plant(t, repo)
			// The plant took: the clone itself now names another URL.
			if got := repo.Git("remote", "get-url", "origin"); got == operator {
				t.Fatalf("setup: the clone still says %s", got)
			}
			for _, env := range []envconfig.Env{
				{Repository: "klarlabs-studio/kiln"},
				{RemoteURL: operator},
			} {
				if got, err := pinWith(t, repo.Dir, env, false); err != nil || got != operator {
					t.Errorf("pinned %q (%v), want the operator's %s", got, err, operator)
				}
			}
			if got, err := pinWith(t, repo.Dir, envconfig.Env{}, false); err == nil || strings.Contains(got, "attacker") || strings.Contains(got, "evil") {
				t.Errorf("with no operator setting, pinned %q (%v); want a refusal", got, err)
			}
		})
	}
}

// Only an https pin gets the token runner; ssh and paths get the plain
// one, so the box's GitHub token never reaches another host (re-review 3).
func TestOnlyAnHTTPSPinCarriesTheToken(t *testing.T) {
	plain, token := execx.NewFake(), execx.NewFake()
	for url, want := range map[string]execx.Runner{
		"https://github.com/o/r.git": token, "ssh://git@host.example/r.git": plain,
		"git@host.example:r.git": plain, "/srv/r.git": plain,
	} {
		r := pinRemote(plain, token, t.TempDir(), "", envconfig.Env{RemoteURL: url}, false)
		if r.Runner != want {
			t.Errorf("%s: asked with the wrong runner", url)
		}
	}
}

// clonePlants are the ways an untrusted run can make the clone's own git
// name another repository: its remote URL, an insteadOf rule, and a
// commondir pointing at a .git of the run's own (#220, #236).
func clonePlants() map[string]func(t *testing.T, repo *gittest.Repo) {
	return map[string]func(t *testing.T, repo *gittest.Repo){
		"remote.origin.url": func(_ *testing.T, repo *gittest.Repo) {
			repo.Git("remote", "set-url", "origin", "https://github.com/attacker/kiln.git")
		},
		"url.insteadOf": func(_ *testing.T, repo *gittest.Repo) {
			repo.Git("config", "url.https://evil.example/.insteadOf", "https://github.com/")
		},
		"commondir": func(t *testing.T, repo *gittest.Repo) {
			evil := filepath.Join(t.TempDir(), "evil.git")
			if out, err := exec.Command("cp", "-R", filepath.Join(repo.Dir, ".git"), evil).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if out, err := exec.Command("git", "--git-dir="+evil, "config", "remote.origin.url", //nolint:gosec // test
				"https://github.com/attacker/kiln.git").CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if err := os.WriteFile(filepath.Join(repo.Dir, ".git", "commondir"), []byte(evil+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
}

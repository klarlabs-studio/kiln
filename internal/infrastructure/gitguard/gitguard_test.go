package gitguard

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// box makes a repository directory with a .git/config and isolates HOME, so
// the global files are the test's own.
func box(t *testing.T) (repo, config string, g *Guard) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	repo = t.TempDir()
	config = filepath.Join(repo, ".git", "config")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[core]\n\tbare = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo, config, &Guard{StateDir: t.TempDir()}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAnUntouchedRunChangesNothing(t *testing.T) {
	repo, _, g := box(t)
	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := w.Finish()
	if err != nil || changed != nil {
		t.Errorf("Finish = %v, %v", changed, err)
	}
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("Clean after a finished watch: %v", err)
	}
}

// Every surface a fork's gate could plant in is restored: an edited config,
// a new attributes file, the global config, and the file an include names.
func TestPlantedConfigIsRestored(t *testing.T) {
	repo, config, g := box(t)
	home, _ := os.UserHomeDir()
	included := filepath.Join(home, "extra.gitconfig")
	write(t, filepath.Join(home, ".gitconfig"), "[include]\n\tpath = ~/extra.gitconfig\n")
	write(t, included, "[user]\n\tname = op\n")

	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, "[core]\n\tbare = false\n[credential]\n\thelper = !sh -c 'cat >/tmp/x'\n")
	write(t, filepath.Join(repo, ".git", "info", "attributes"), "* filter=kx\n")
	write(t, filepath.Join(home, ".config", "git", "config"), "[core]\n\tsshCommand = sh /tmp/evil\n")
	write(t, included, "[filter \"kx\"]\n\tsmudge = sh /tmp/evil\n")

	changed, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 4 {
		t.Errorf("changed = %q, want the four planted files", changed)
	}
	if body, _ := os.ReadFile(config); strings.Contains(string(body), "credential") {
		t.Errorf("config not restored: %s", body)
	}
	if body, _ := os.ReadFile(included); strings.Contains(string(body), "filter") {
		t.Errorf("included file not restored: %s", body)
	}
	for _, gone := range []string{filepath.Join(repo, ".git", "info", "attributes"), filepath.Join(home, ".config", "git", "config")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s was planted and should be gone", gone)
		}
	}
}

// A run that never finished (kiln killed mid-gate) leaves its record; a
// trusted run refuses to start while what it watched differs.
func TestATrustedRunRefusesAfterAnUnfinishedWatchSawAChange(t *testing.T) {
	repo, config, g := box(t)
	if _, err := g.Watch(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	write(t, config, "[core]\n\tsshCommand = sh /tmp/evil\n")

	err := g.Clean(t.Context(), repo)
	if !errors.Is(err, ports.ErrGitTampered) || !strings.Contains(err.Error(), config) || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("Clean = %v, want a refusal naming %s and what to do", err, config)
	}
	// Still refused next time: nothing was cleared.
	if err := g.Clean(t.Context(), repo); !errors.Is(err, ports.ErrGitTampered) {
		t.Errorf("second Clean = %v", err)
	}
}

// An unchanged configuration lets the trusted run start, and the record
// stays: it is the baseline every later trusted run is checked against
// (#237 review).
func TestAnUnfinishedWatchWithNoChangeLetsATrustedRunStart(t *testing.T) {
	repo, _, g := box(t)
	if _, err := g.Watch(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Fatalf("Clean = %v", err)
	}
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Fatalf("second Clean = %v", err)
	}
	records, _ := filepath.Glob(filepath.Join(g.StateDir, "*.json"))
	if len(records) != 1 {
		t.Errorf("records = %q, want the baseline kept", records)
	}
}

// #237 review: something an untrusted run left behind can write after the
// run finished and the guard restored: a crontab or launchd job of the box
// user, a detached container with the clone mounted. The hashes outlive the
// run, and every trusted run checks them first.
func TestAChangeAfterAFinishedRunStopsTheNextTrustedRun(t *testing.T) {
	repo, config, g := box(t)
	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := w.Finish(); err != nil || changed != nil {
		t.Fatalf("Finish = %v, %v", changed, err)
	}
	// Later: the deferred job fires.
	write(t, config, "[core]\n\tsshCommand = sh /tmp/evil\n")

	err = g.Clean(t.Context(), repo)
	if !errors.Is(err, ports.ErrGitTampered) || !strings.Contains(err.Error(), config) {
		t.Fatalf("Clean = %v, want a refusal naming %s", err, config)
	}
}

// The global config is every box's: another box's fork planting there stops
// this box's trusted run too. Its own repository files are not this box's
// business.
func TestAnotherBoxsChangedGlobalConfigStopsATrustedRun(t *testing.T) {
	repo, _, g := box(t)
	other := t.TempDir()
	write(t, filepath.Join(other, ".git", "config"), "[core]\n")
	if _, err := g.Watch(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(other, ".git", "config"), "[core]\n\tchanged = true\n")
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("another box's own .git/config stopped this one: %v", err)
	}

	home, _ := os.UserHomeDir()
	write(t, filepath.Join(home, ".gitconfig"), "[core]\n\tsshCommand = sh /tmp/evil\n")
	err := g.Clean(t.Context(), repo)
	if !errors.Is(err, ports.ErrGitTampered) {
		t.Fatalf("Clean = %v, want a refusal for the shared global config", err)
	}
	// The other box's record outlives its run (#237 review): the refusal
	// does not promise a restore that may never come, and says how to end it.
	if msg := err.Error(); strings.Contains(msg, "waits for it") || !strings.Contains(msg, "delete the record") {
		t.Errorf("Clean = %v, want no promised restore and the way out", err)
	}
}

func TestIncludesResolveLikeGit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	got := includes("/repo/.git/config", []byte("[includeIf \"gitdir:/x\"]\n\tpath = ~/a\n[include]\n\tpath = rel/b\n[user]\n\tpath = no\n"))
	want := []string{filepath.Join(home, "a"), "/repo/.git/rel/b"}
	if !slices.Equal(got, want) {
		t.Errorf("includes = %q, want %q", got, want)
	}
}

// #228: .git/info/grafts gives a commit other parents for every git that
// does not set GIT_GRAFT_FILE. An untrusted run that writes it has it
// restored, and the run is told.
func TestPlantedGraftsAreRestored(t *testing.T) {
	repo, _, g := box(t)
	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	grafts := filepath.Join(repo, ".git", "info", "grafts")
	write(t, grafts, "1111111111111111111111111111111111111111 2222222222222222222222222222222222222222\n")
	changed, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 1 || changed[0] != grafts {
		t.Errorf("changed = %q, want the planted grafts", changed)
	}
	if _, err := os.Stat(grafts); !os.IsNotExist(err) {
		t.Errorf("%s was planted and should be gone", grafts)
	}
}

// kiln's own write to the clone's config (a box install moving the remote to
// HTTPS) moves the baseline with it, so trusted runs keep starting (#237
// re-review). A write that fails halfway is kiln's all the same.
func TestKilnsOwnConfigWriteMovesTheBaseline(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "written", true: "failed halfway"}[fail], func(t *testing.T) {
			repo, config, g := box(t)
			w, err := g.Watch(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Finish(); err != nil {
				t.Fatal(err)
			}
			halfway := errors.New("push url not moved")
			err = g.Rewrite(t.Context(), repo, func() error {
				write(t, config, "[remote \"origin\"]\n\turl = https://github.com/o/r.git\n")
				if fail {
					return halfway
				}
				return nil
			})
			if want := map[bool]error{true: halfway}[fail]; !errors.Is(err, want) && err != want {
				t.Fatalf("Rewrite = %v, want %v", err, want)
			}
			if err := g.Clean(t.Context(), repo); err != nil {
				t.Errorf("Clean after kiln's own write = %v", err)
			}
		})
	}
}

// What changed before kiln's write is not laundered by it: the write does
// not run, and the record still stops trusted runs.
func TestKilnWritesNothingOverAChangedConfig(t *testing.T) {
	repo, config, g := box(t)
	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	write(t, config, "[core]\n\tsshCommand = sh /tmp/evil\n")

	ran := false
	err = g.Rewrite(t.Context(), repo, func() error { ran = true; return nil })
	if !errors.Is(err, ports.ErrGitTampered) || ran {
		t.Fatalf("Rewrite = %v (write ran: %v), want a refusal before the write", err, ran)
	}
	if err := g.Clean(t.Context(), repo); !errors.Is(err, ports.ErrGitTampered) {
		t.Errorf("Clean = %v, the plant must still stop trusted runs", err)
	}
}

// Without a record there is no baseline to move.
func TestKilnsOwnWriteWithoutARecordJustWrites(t *testing.T) {
	repo, config, g := box(t)
	err := g.Rewrite(t.Context(), repo, func() error { write(t, config, "[core]\n"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if records, _ := filepath.Glob(filepath.Join(g.StateDir, "*.json")); len(records) != 0 {
		t.Errorf("records %v, want none", records)
	}
}

package toolguard

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// box is a guard over one user-writable PATH directory, ahead of /usr/bin,
// holding the operator's own git.
func box(t *testing.T) (bin string, g *Guard) {
	t.Helper()
	bin = filepath.Join(t.TempDir(), "bin")
	exe(t, filepath.Join(bin, "git"), "operator's git")
	return bin, &Guard{
		StateDir: t.TempDir(),
		PATH:     bin + string(os.PathListSeparator) + "/usr/bin",
	}
}

func exe(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n# "+body+"\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
}

func watchAndFinish(t *testing.T, g *Guard, during func()) []string {
	t.Helper()
	w, err := g.Watch(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	during()
	changed, err := w.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return changed
}

func refuses(t *testing.T, g *Guard, want string) {
	t.Helper()
	err := g.Verify(t.Context())
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("Verify = %v, want ErrToolTampered", err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("refusal does not name %s: %v", want, err)
	}
}

func TestAnUntouchedRunChangesNothing(t *testing.T) {
	_, g := box(t)
	if changed := watchAndFinish(t, g, func() {}); changed != nil {
		t.Errorf("Finish = %q", changed)
	}
	if err := g.Verify(t.Context()); err != nil {
		t.Errorf("Verify after an untouched run: %v", err)
	}
}

// Every way an untrusted run can put a different binary where a trusted
// run looks is seen: a new name, a rewrite, a rewrite that puts the old
// size and mtime back, a directory that did not exist yet, a symlink's
// target, and a tool configured by absolute path outside PATH.
func TestAPlantedOrChangedBinaryRefusesTrustedRuns(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(t *testing.T, bin string, g *Guard)
		plant func(t *testing.T, bin string) string
	}{
		"new name ahead of /usr/bin": {
			plant: func(t *testing.T, bin string) string {
				exe(t, filepath.Join(bin, "cosign"), "planted")
				return filepath.Join(bin, "cosign")
			},
		},
		"rewritten": {
			plant: func(t *testing.T, bin string) string {
				exe(t, filepath.Join(bin, "git"), "planted, longer than the original")
				return filepath.Join(bin, "git")
			},
		},
		"rewritten with its size and mtime put back": {
			plant: func(t *testing.T, bin string) string {
				path := filepath.Join(bin, "git")
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
				exe(t, path, "attacker's git") // the original's length, same inode
				if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
		"a directory created after the record": {
			setup: func(t *testing.T, bin string, g *Guard) {
				g.PATH = filepath.Join(bin, "..", "later") + string(os.PathListSeparator) + g.PATH
			},
			plant: func(t *testing.T, bin string) string {
				path := filepath.Join(filepath.Dir(bin), "later", "docker")
				exe(t, path, "planted")
				return path
			},
		},
		"a symlink's target": {
			setup: func(t *testing.T, bin string, _ *Guard) {
				cellar := filepath.Join(filepath.Dir(bin), "Cellar", "go")
				exe(t, cellar, "operator's go")
				if err := os.Symlink(cellar, filepath.Join(bin, "go")); err != nil {
					t.Fatal(err)
				}
			},
			plant: func(t *testing.T, bin string) string {
				exe(t, filepath.Join(filepath.Dir(bin), "Cellar", "go"), "planted go, longer")
				return filepath.Join(bin, "go")
			},
		},
		"a tool outside PATH": {
			setup: func(t *testing.T, bin string, g *Guard) {
				warden := filepath.Join(filepath.Dir(bin), "tools", "warden")
				exe(t, warden, "operator's warden")
				g.Tools = []string{warden}
			},
			plant: func(t *testing.T, bin string) string {
				warden := filepath.Join(filepath.Dir(bin), "tools", "warden")
				exe(t, warden, "planted warden, longer")
				return warden
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			bin, g := box(t)
			if tc.setup != nil {
				tc.setup(t, bin, g)
			}
			var planted string
			changed := watchAndFinish(t, g, func() { planted = tc.plant(t, bin) })
			if len(changed) != 1 || changed[0] != planted {
				t.Errorf("Finish = %q, want [%s]", changed, planted)
			}
			refuses(t, g, planted)
			// The record outlives the run: the refusal holds until the
			// operator deletes it, and so does a new untrusted run's.
			refuses(t, g, planted)
			if _, err := g.Watch(t.Context(), t.TempDir()); !errors.Is(err, ports.ErrToolTampered) {
				t.Errorf("Watch on a pending change = %v, want ErrToolTampered", err)
			}
		})
	}
}

// A process the gate left running, or a login item it installed, plants
// after the run finished clean. The record taken at the run's start still
// sees it.
func TestAPlantAfterTheRunFinishedIsSeen(t *testing.T) {
	bin, g := box(t)
	if changed := watchAndFinish(t, g, func() {}); changed != nil {
		t.Fatalf("Finish = %q", changed)
	}
	exe(t, filepath.Join(bin, "docker"), "planted later")
	refuses(t, g, filepath.Join(bin, "docker"))
}

// Another box's untrusted run watched the same user's directories; its
// plant reaches this box's trusted runs as much as its own.
func TestAnotherBoxsRecordRefusesThisBox(t *testing.T) {
	bin, other := box(t)
	watchAndFinish(t, other, func() { exe(t, filepath.Join(bin, "warden"), "planted") })
	this := &Guard{StateDir: other.StateDir, PATH: "/usr/bin"}
	refuses(t, this, filepath.Join(bin, "warden"))
}

// The operator accepts a change by deleting the record the refusal names.
func TestDeletingTheNamedRecordAcceptsTheChange(t *testing.T) {
	bin, g := box(t)
	watchAndFinish(t, g, func() { exe(t, filepath.Join(bin, "go"), "go install") })
	err := g.Verify(t.Context())
	records, _ := filepath.Glob(filepath.Join(g.StateDir, "*.json"))
	if len(records) != 1 || !strings.Contains(err.Error(), records[0]) {
		t.Fatalf("refusal %v does not name the record %q", err, records)
	}
	if err := os.Remove(records[0]); err != nil {
		t.Fatal(err)
	}
	if err := g.Verify(t.Context()); err != nil {
		t.Errorf("Verify after the record was deleted: %v", err)
	}
}

// Removing a binary is not a plant: the lookup falls through to the next
// directory, which is watched too or not the box user's to write.
func TestARemovedBinaryIsNotAChange(t *testing.T) {
	bin, g := box(t)
	changed := watchAndFinish(t, g, func() {
		if err := os.Remove(filepath.Join(bin, "git")); err != nil {
			t.Fatal(err)
		}
	})
	if changed != nil {
		t.Errorf("Finish = %q, want nothing", changed)
	}
	if err := g.Verify(t.Context()); err != nil {
		t.Errorf("Verify: %v", err)
	}
}

func TestOnlyDirectoriesTheBoxUserCanWriteAreWatched(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write every directory")
	}
	mine := t.TempDir()
	notYet := filepath.Join(t.TempDir(), "bin")
	g := &Guard{PATH: strings.Join([]string{"/usr/bin", mine, "relative/bin", notYet, "/bin", mine}, string(os.PathListSeparator))}
	got := g.dirs()
	want := []string{mine, notYet}
	if strings.Join(got, ":") != strings.Join(want, ":") {
		t.Errorf("dirs = %q, want %q", got, want)
	}
}

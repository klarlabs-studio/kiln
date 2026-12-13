package toolguard

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// #173: Codex's app-server daemon re-creates ~/.local/bin/codex now and
// then, pointing at the same release it pointed at before. The link is a
// new inode; the file a lookup executes is the same one, untouched. That is
// a relink, not a plant, and it must not stop every box's trusted runs.
//
// codexBox lays that out: bin/codex -> codex/current/bin/codex, where
// codex/current -> releases/1 (an absolute and a relative link, a chain of
// two), with bin a user-writable PATH directory.
type codexBox struct {
	bin, root, release, link string
	g                        *Guard
	log                      *recordingLog
}

func newCodexBox(t *testing.T) *codexBox {
	t.Helper()
	bin, g := box(t)
	root := filepath.Join(filepath.Dir(bin), "codex")
	release := filepath.Join(root, "releases", "1", "bin", "codex")
	exe(t, release, "codex 1")
	symlink(t, filepath.Join("releases", "1"), filepath.Join(root, "current"))
	link := filepath.Join(bin, "codex")
	symlink(t, filepath.Join(root, "current", "bin", "codex"), link)
	log := &recordingLog{}
	g.Log = log
	return &codexBox{bin: bin, root: root, release: release, link: link, g: g, log: log}
}

func symlink(t *testing.T, target, at string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, at); err != nil {
		t.Fatal(err)
	}
}

// relink removes the link at path and makes it again with target, the way
// `ln -sf` and an updater do: a new inode, a new ctime.
func relink(t *testing.T, target, at string) {
	t.Helper()
	time.Sleep(5 * time.Millisecond)
	tmp := at + ".tmp"
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, at); err != nil {
		t.Fatal(err)
	}
}

func passes(t *testing.T, g *Guard) {
	t.Helper()
	if err := g.Verify(t.Context()); err != nil {
		t.Fatalf("Verify = %v, want a trusted run to start", err)
	}
}

// Re-created links that resolve to the same, untouched file are relinks:
// the run is not failed, trusted runs start, and the relink is said.
func TestARelinkToTheSameUntouchedFileIsNotAPlant(t *testing.T) {
	for name, remake := range map[string]func(t *testing.T, c *codexBox){
		"the PATH entry, as it was": func(t *testing.T, c *codexBox) {
			relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
		},
		"the PATH entry, relative now": func(t *testing.T, c *codexBox) {
			rel, err := filepath.Rel(c.bin, filepath.Join(c.root, "current", "bin", "codex"))
			if err != nil {
				t.Fatal(err)
			}
			relink(t, rel, c.link)
		},
		"the PATH entry, straight at the release": func(t *testing.T, c *codexBox) {
			relink(t, c.release, c.link)
		},
		"a link further down the chain": func(t *testing.T, c *codexBox) {
			relink(t, filepath.Join("releases", "1"), filepath.Join(c.root, "current"))
			relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCodexBox(t)
			if changed := watchAndFinish(t, c.g, func() { remake(t, c) }); changed != nil {
				t.Errorf("Finish = %q, want a relink to pass", changed)
			}
			passes(t, c.g)
			if !c.log.said("relink", c.link) {
				t.Errorf("the relink of %s was not reported: %q", c.link, c.log.lines())
			}
		})
	}
}

// The relink the issue saw came from a daemon, after the untrusted run had
// finished; the record outlives the run, and still lets it through.
func TestARelinkAfterTheRunFinishedIsNotAPlant(t *testing.T) {
	c := newCodexBox(t)
	if changed := watchAndFinish(t, c.g, func() {}); changed != nil {
		t.Fatalf("Finish = %q", changed)
	}
	relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
	passes(t, c.g)
	// And another box, reading the same record.
	passes(t, &Guard{StateDir: c.g.StateDir, PATH: "/usr/bin"})
}

// Every way to make a re-created link run something else still refuses, as
// before #173.
func TestARelinkThatChangesWhatRunsStillRefuses(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, c *codexBox){
		"pointed at another file": func(t *testing.T, c *codexBox) {
			evil := filepath.Join(c.root, "evil")
			exe(t, evil, "planted")
			relink(t, evil, c.link)
		},
		"pointed at another release, via the chain": func(t *testing.T, c *codexBox) {
			exe(t, filepath.Join(c.root, "releases", "2", "bin", "codex"), "planted")
			relink(t, filepath.Join("releases", "2"), filepath.Join(c.root, "current"))
		},
		"the target rewritten in place": func(t *testing.T, c *codexBox) {
			relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
			exe(t, c.release, "planted, longer than codex 1")
		},
		"the target rewritten in place, its size and mtime put back": func(t *testing.T, c *codexBox) {
			info, err := os.Stat(c.release)
			if err != nil {
				t.Fatal(err)
			}
			relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
			exe(t, c.release, "planted") // codex 1's length
			if err := os.Chtimes(c.release, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		},
		"the target replaced by another file of the same name": func(t *testing.T, c *codexBox) {
			relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
			swap := c.release + ".new"
			exe(t, swap, "codex 1") // the same bytes, another file
			if err := os.Rename(swap, c.release); err != nil {
				t.Fatal(err)
			}
		},
		"the link replaced by a hard link to the same file": func(t *testing.T, c *codexBox) {
			if err := os.Remove(c.link); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(c.release, c.link); err != nil {
				t.Skipf("no hard links here: %v", err)
			}
		},
		"the link replaced by a copy of the same file": func(t *testing.T, c *codexBox) {
			if err := os.Remove(c.link); err != nil {
				t.Fatal(err)
			}
			exe(t, c.link, "codex 1")
		},
		"a new name linked to the same file": func(t *testing.T, c *codexBox) {
			symlink(t, c.release, filepath.Join(c.bin, "codex-2"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCodexBox(t)
			changed := watchAndFinish(t, c.g, func() { plant(t, c) })
			if len(changed) == 0 {
				t.Fatalf("Finish = nothing, want the change seen")
			}
			refuses(t, c.g, c.bin)
		})
	}
}

// A hard link to the target, made before the record, is another name for
// the same file: writing through it changes the file the link resolves to.
func TestATargetRewrittenThroughAHardLinkRefuses(t *testing.T) {
	c := newCodexBox(t)
	alias := filepath.Join(filepath.Dir(c.bin), "alias")
	if err := os.Link(c.release, alias); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	watchAndFinish(t, c.g, func() {
		relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
		f, err := os.OpenFile(alias, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // test fixture
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("planted\n")
		_ = f.Close()
	})
	refuses(t, c.g, c.link)
}

// A link that was dangling when the record was taken resolves to nothing
// it can be compared with: re-created, it refuses (fail closed).
func TestARelinkedDanglingLinkRefuses(t *testing.T) {
	bin, g := box(t)
	missing := filepath.Join(t.TempDir(), "not-yet")
	link := filepath.Join(bin, "codex")
	symlink(t, missing, link)
	watchAndFinish(t, g, func() {
		relink(t, missing, link)
		exe(t, missing, "planted")
	})
	refuses(t, g, link)
}

// A record taken before #173 has no resolved paths: a re-created link
// cannot be shown to be a relink, and refuses as it did.
func TestARecordWithoutResolvedPathsRefusesARelink(t *testing.T) {
	c := newCodexBox(t)
	watchAndFinish(t, c.g, func() {})
	records, _ := filepath.Glob(filepath.Join(c.g.StateDir, "*.json"))
	if len(records) != 1 {
		t.Fatalf("records = %q", records)
	}
	rec, err := load(records[0])
	if err != nil {
		t.Fatal(err)
	}
	for path, fp := range rec.Files {
		fp.Resolved = ""
		rec.Files[path] = fp
	}
	if err := rec.write(records[0]); err != nil {
		t.Fatal(err)
	}
	passes(t, c.g) // nothing changed: an old record still matches
	relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
	refuses(t, c.g, c.link)
}

// Time of check, time of use. A link swapped away is caught by every check
// that sees it swapped. Swapped back before the next check, it is
// indistinguishable from a relink: the same residual a binary planted under
// a new name and removed again before the next check already had (#167), so
// #173 opens no window that was closed. The ADR (0007) records this.
func TestALinkSwappedAwayIsCaughtWhileItIsSwapped(t *testing.T) {
	c := newCodexBox(t)
	watchAndFinish(t, c.g, func() {})
	evil := filepath.Join(c.root, "evil")
	exe(t, evil, "planted")
	relink(t, evil, c.link)
	refuses(t, c.g, c.link)

	relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link)
	passes(t, c.g) // the residual, pinned so that changing it is deliberate

	// The same residual without a link: planted, then removed.
	planted := filepath.Join(c.bin, "docker")
	exe(t, planted, "planted")
	refuses(t, c.g, planted)
	if err := os.Remove(planted); err != nil {
		t.Fatal(err)
	}
	passes(t, c.g)
}

// A link swapped while the check reads it: the entry it saw and the file it
// resolved belong to different links. That is never a relink.
func TestALinkSwappedDuringTheCheckIsNotARelink(t *testing.T) {
	c := newCodexBox(t)
	watchAndFinish(t, c.g, func() {})
	evil := filepath.Join(c.root, "evil")
	exe(t, evil, "planted")
	relink(t, evil, c.link)

	var once sync.Once
	afterLstat = func(path string) {
		if path == c.link {
			once.Do(func() { relink(t, filepath.Join(c.root, "current", "bin", "codex"), c.link) })
		}
	}
	t.Cleanup(func() { afterLstat = nil })
	refuses(t, c.g, c.link)
}

// recordingLog keeps what the guard said.
type recordingLog struct {
	mu  sync.Mutex
	got []string
}

func (l *recordingLog) add(level, msg string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.got = append(l.got, level+" "+msg+" "+fmt.Sprint(kv...))
}
func (l *recordingLog) Debug(msg string, kv ...any) { l.add("DEBUG", msg, kv...) }
func (l *recordingLog) Info(msg string, kv ...any)  { l.add("INFO", msg, kv...) }
func (l *recordingLog) Warn(msg string, kv ...any)  { l.add("WARN", msg, kv...) }
func (l *recordingLog) Error(msg string, kv ...any) { l.add("ERROR", msg, kv...) }
func (l *recordingLog) With(...any) ports.Logger    { return l }
func (l *recordingLog) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.got...)
}
func (l *recordingLog) said(words ...string) bool {
	for _, line := range l.lines() {
		all := true
		for _, w := range words {
			all = all && strings.Contains(line, w)
		}
		if all {
			return true
		}
	}
	return false
}

// A platform without inodes or change times (stat_other) cannot show that
// a link resolves to the same file: a relink there refuses (fail closed).
func TestARelinkWithoutInodeOrChangeTimeIsAChange(t *testing.T) {
	file := stat{Mode: 0o100755, Size: 10, Mtime: 1, Ctime: 2, Ino: 3, Dev: 4}
	link := func(ino uint64) stat { return stat{Mode: 0o120755, Size: 5, Mtime: 1, Ctime: 1, Ino: ino, Dev: 4} }
	for name, target := range map[string]stat{
		"no inode":       {Mode: file.Mode, Size: file.Size, Mtime: file.Mtime, Ctime: file.Ctime, Dev: file.Dev},
		"no change time": {Mode: file.Mode, Size: file.Size, Mtime: file.Mtime, Ino: file.Ino, Dev: file.Dev},
		"neither":        {Mode: file.Mode, Size: file.Size, Mtime: file.Mtime},
	} {
		t.Run(name, func(t *testing.T) {
			was := fingerprint{Self: link(7), Target: target, Resolved: "/opt/codex"}
			now := fingerprint{Self: link(8), Target: target, Resolved: "/opt/codex"}
			if got := compare(was, now); got != changedFile {
				t.Errorf("compare = %v, want a change", got)
			}
		})
	}
	was := fingerprint{Self: link(7), Target: file, Resolved: "/opt/codex"}
	now := fingerprint{Self: link(8), Target: file, Resolved: "/opt/codex"}
	if got := compare(was, now); got != relinked {
		t.Errorf("with inode and change time: compare = %v, want a relink", got)
	}
}

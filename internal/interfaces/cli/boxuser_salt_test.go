package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// queueSection is the macOS root script's steps that make the line's
// directory and its files, made runnable without root: chown runs hook (a
// box's move at that moment, its window), stat says root owns everything
// (the worst case: a box's planted entry looks root's), and date is fixed,
// so a name derived from it can be planted.
func queueSection(t *testing.T) string {
	t.Helper()
	script := testPlan(t, "darwin", operatorHome(t)).script()
	start := strings.Index(script, "ASIDE=\"$(")
	if start < 0 { // before the quarantine (#290's first review)
		start = strings.Index(script, "if [ -e \"$SLOT_DIR/queue\" ] || [ -L \"$SLOT_DIR/queue\" ]; then")
	}
	loop := strings.Index(script[start:], "for e in \"$SLOT_DIR/queue/.seq")
	if start < 0 || loop < 0 {
		t.Fatal("the root script has no queue section")
	}
	end := start + loop + strings.Index(script[start+loop:], "\ndone\n") + len("\ndone\n")
	if next, _, ok := strings.Cut(script[end:], "\n"); ok && strings.Contains(next, "look, then remove") {
		end += len(next) + 1
	}
	section := script[start:end]
	section = strings.ReplaceAll(section, darwinTools.chown, "chownstub")
	section = strings.ReplaceAll(section, darwinTools.statOwner, "owner0")
	section = strings.ReplaceAll(section, darwinTools.date, "datestub")
	section = strings.ReplaceAll(section, darwinTools.mv+" ", "mvstub ")
	return section
}

// runQueueSection runs it on slots, with hook as what a box does whenever
// root changes an owner.
func runQueueSection(t *testing.T, slots, hook string) (string, error) {
	return runQueueSectionMv(t, slots, hook, "")
}

// runQueueSectionMv is runQueueSection with mvHook run before every mv.
func runQueueSectionMv(t *testing.T, slots, hook, mvHook string) (string, error) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("runs the macOS script with BSD mv")
	}
	prog := "set -eu\ndie() { echo \"$*\" >&2; exit 1; }\ndatestub() { echo TS; }\n" +
		// A box's entry carries .box: stat says it is uid 501's.
		"owner0() { if [ -e \"$1/.box\" ]; then echo 501; else echo 0; fi; }\n" +
		"chownstub() { " + hook + " :; }\nmvstub() { " + mvHook + " /bin/mv \"$@\"; }\nSLOT_DIR=" + sq(slots) + "\n" + queueSection(t)
	out, err := exec.Command("/bin/sh", "-c", prog).CombinedOutput()
	return string(out), err
}

// slotsIn makes a slot directory in a parent only "root" (this test) writes.
func slotsIn(t *testing.T) string {
	t.Helper()
	slots := filepath.Join(t.TempDir(), "slots")
	if err := os.Mkdir(slots, 0o770); err != nil {
		t.Fatal(err)
	}
	return slots
}

// victimDir is a directory a box would have root change or fill.
func victimDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "etc")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// untouchedDir fails unless dir is still 0755 and empty.
func untouchedDir(t *testing.T, dir string) {
	t.Helper()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if info.Mode()&(os.ModePerm|os.ModeSticky|os.ModeSetgid) != 0o755 || len(entries) != 0 {
		t.Errorf("%s was changed: mode %v, %d entries", dir, info.Mode(), len(entries))
	}
}

// A box plants queue as a symlink while root makes the line (review of
// #290): root never changes the mode of what it points to.
func TestTheRootScriptNeverFollowsAQueuePlantedInItsWindow(t *testing.T) {
	slots, victim := slotsIn(t), victimDir(t)
	once := filepath.Join(filepath.Dir(slots), "planted")
	hook := "if [ ! -e " + sq(once) + " ]; then : > " + sq(once) + "; " +
		"if [ -d \"$SLOT_DIR/queue\" ]; then /bin/mv \"$SLOT_DIR/queue\" \"$SLOT_DIR/gone\"; fi; " +
		"/bin/ln -s " + sq(victim) + " \"$SLOT_DIR/queue\"; fi;"
	out, err := runQueueSection(t, slots, hook)
	untouchedDir(t, victim)
	if err == nil {
		if info, lerr := os.Lstat(filepath.Join(slots, "queue")); lerr != nil || !info.IsDir() {
			t.Errorf("the script went on without a directory at queue: %v %s", lerr, out)
		}
	}
}

// A box plants the name root moves an old entry aside to as a symlink to a
// directory (review of #290): nothing is moved into it.
func TestTheRootScriptNeverMovesIntoAPlantedAsideName(t *testing.T) {
	slots, victim := slotsIn(t), victimDir(t)
	if err := os.WriteFile(filepath.Join(slots, "queue"), []byte("a box's\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(slots, "queue.not-root.TS")); err != nil {
		t.Fatal(err)
	}
	out, err := runQueueSection(t, slots, "")
	untouchedDir(t, victim)
	if err != nil {
		t.Fatalf("the script stopped: %v\n%s", err, out)
	}
}

// A file a box planted at queue is set aside where only root reaches it,
// and the line is root's new directory.
func TestTheRootScriptReplacesAFilePlantedAtQueue(t *testing.T) {
	slots := slotsIn(t)
	if err := os.WriteFile(filepath.Join(slots, "queue"), []byte("a box's\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runQueueSection(t, slots, "")
	if err != nil {
		t.Fatalf("the script stopped: %v\n%s", err, out)
	}
	info, err := os.Lstat(filepath.Join(slots, "queue"))
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSticky == 0 {
		t.Fatalf("queue is not a fresh sticky directory: %v %v", info, err)
	}
	set, _ := filepath.Glob(filepath.Join(filepath.Dir(slots), ".kiln-aside", "*", "queue"))
	if len(set) != 1 {
		t.Errorf("the planted file is not in root's quarantine: %v\n%s", set, out)
	}
	if !strings.Contains(out, "look, then remove it") {
		t.Errorf("the operator is not told what was set aside:\n%s", out)
	}
}

// A box user can make .salt before the install script runs, as a hard
// link to a file of root's: the script never changes the mode or owner of
// what stands there, nor writes it, but replaces the name (review of #290).
func TestTheRootScriptNeverChangesAPlantedSalt(t *testing.T) {
	slots := slotsIn(t)
	victim := filepath.Join(t.TempDir(), "master.passwd")
	if err := os.WriteFile(victim, []byte("root:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	salt := filepath.Join(slots, ".salt")
	if err := os.Link(victim, salt); err != nil {
		t.Skipf("cannot hard-link here: %v", err)
	}
	if out, err := runQueueSection(t, slots, ""); err != nil {
		t.Fatalf("the script stopped: %v\n%s", err, out)
	}
	info, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(victim); string(data) != "root:secret\n" || info.Mode().Perm() != 0o600 {
		t.Errorf("the linked file was changed: %q, mode %o", data, info.Mode().Perm())
	}
	now, err := os.Stat(salt)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(info, now) || now.Mode().Perm() != 0o640 || now.Size() != 32 {
		t.Errorf(".salt is still the planted link, or not a fresh 32-byte 0640 file: mode %o, size %d", now.Mode().Perm(), now.Size())
	}
}

// A box that wins the last rename, planting its own directory at queue
// just before root's lands, stops the script: what stands under the name
// is checked after every move (review of #290).
func TestTheRootScriptStopsWhenABoxWinsTheLastMove(t *testing.T) {
	slots := slotsIn(t)
	hook := "case \"$2\" in *.kiln-root.*) if [ ! -e \"$SLOT_DIR/queue\" ]; then /bin/mkdir \"$SLOT_DIR/queue\"; : > \"$SLOT_DIR/queue/.box\"; fi ;; esac;"
	out, err := runQueueSectionMv(t, slots, "", hook)
	if err == nil || !strings.Contains(out, "raced") {
		t.Errorf("the script went on with a box's directory at queue: %v\n%s", err, out)
	}
}

// The last rename never follows a link at queue (#290 re-review): with a
// plain mv -f, a symlink to a directory planted just before it would make
// root move its 3770 root:_kiln directory into the link's target.
func TestTheRootScriptsLastRenameNeverFollowsALinkAtQueue(t *testing.T) {
	for goos, flag := range map[string]string{"darwin": "-fh", "linux": "-fT"} {
		script := testPlan(t, goos, operatorHome(t)).script()
		tl := darwinTools
		if goos == "linux" {
			tl = linuxTools
		}
		if want := tl.mv + " " + flag + " \"$qtmp\" \"$SLOT_DIR/queue\""; !strings.Contains(script, want) {
			t.Errorf("%s: the root script lacks %q", goos, want)
		}
	}
	slots, victim := slotsIn(t), victimDir(t)
	hook := "case \"$2\" in *.kiln-root.*) case \"$3\" in */queue) /bin/rm -f \"$SLOT_DIR/queue\"; /bin/ln -s " + sq(victim) + " \"$SLOT_DIR/queue\" ;; esac ;; esac;"
	_, _ = runQueueSectionMv(t, slots, "", hook)
	untouchedDir(t, victim)
}

// A quarantine directory that is there already is used only when it is
// root's own, mode 0700, and not a link: what root sets aside goes nowhere
// a box can reach (#290 re-review).
func TestTheRootScriptRefusesAnAsideDirectoryThatIsNotRootsAlone(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, aside string){
		"open to others": func(t *testing.T, aside string) {
			if err := os.Mkdir(aside, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"a box's": func(t *testing.T, aside string) {
			if err := os.Mkdir(aside, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(aside, ".box"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a link": func(t *testing.T, aside string) {
			// To a 0700 directory "root" owns, so only the link gives it away.
			target := victimDir(t)
			if err := os.Chmod(target, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, aside); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			slots := slotsIn(t)
			plant(t, filepath.Join(filepath.Dir(slots), ".kiln-aside"))
			if out, err := runQueueSection(t, slots, ""); err == nil || !strings.Contains(out, ".kiln-aside") {
				t.Errorf("the script used it: %v\n%s", err, out)
			}
		})
	}
	slots := slotsIn(t)
	if err := os.Mkdir(filepath.Join(filepath.Dir(slots), ".kiln-aside"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := runQueueSection(t, slots, ""); err != nil {
		t.Errorf("root's own 0700 quarantine was refused: %v\n%s", err, out)
	}
}

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// queueFileLoop is the root script's loop that makes .seq, .turn and the
// salt, made runnable without root: chown does nothing and stat says root
// owns everything, the worst case, where a box's planted file looks root's.
func queueFileLoop(t *testing.T, goos string) string {
	t.Helper()
	script := testPlan(t, goos, operatorHome(t)).script()
	start := strings.Index(script, "for e in \"$SLOT_DIR/queue/.seq")
	if start < 0 {
		t.Fatal("the root script has no loop over the queue's files")
	}
	end := strings.Index(script[start:], "\ndone\n")
	loop := script[start : start+end+len("\ndone\n")]
	t2 := darwinTools
	if goos == "linux" {
		t2 = linuxTools
	}
	loop = strings.ReplaceAll(loop, t2.chown, "/usr/bin/true")
	loop = strings.ReplaceAll(loop, t2.statOwner, "owner0")
	return loop
}

// A box user can make .salt before the install script runs, as a hard
// link to a file of root's: the script never changes the mode or owner of
// what stands there, nor writes it, but replaces the name (review of #290).
func TestTheRootScriptNeverChangesAPlantedSalt(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("runs the macOS script's loop")
	}
	slots := t.TempDir()
	if err := os.Mkdir(filepath.Join(slots, "queue"), 0o770); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "master.passwd")
	if err := os.WriteFile(victim, []byte("root:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	salt := filepath.Join(slots, ".salt")
	if err := os.Link(victim, salt); err != nil {
		t.Skipf("cannot hard-link here: %v", err)
	}
	prog := "set -eu\ndie() { echo \"$*\" >&2; exit 1; }\nowner0() { echo 0; }\nSLOT_DIR=" + sq(slots) + "\n" + queueFileLoop(t, "darwin")
	if out, err := exec.Command("/bin/sh", "-c", prog).CombinedOutput(); err != nil {
		t.Fatalf("the loop failed: %v\n%s\n%s", err, out, prog)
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

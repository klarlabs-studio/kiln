package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Boxes on different users still take the machine's build slots in turn
// (ADR 0010), from one directory every box user can write: the _kiln
// group's, root's, 2770 (ADR 0017, change 2). The daemon names it.
func TestABoxUserTakesTheSharedSlots(t *testing.T) {
	home := operatorHome(t)
	for goos, want := range map[string]string{"darwin": "/Library/Kiln/slots", "linux": "/var/lib/kiln/slots"} {
		t.Run(goos, func(t *testing.T) {
			p := testPlan(t, goos, home)
			if got := p.daemon.env["KILN_SLOT_DIR"]; got != want {
				t.Errorf("KILN_SLOT_DIR = %q, want the shared %q", got, want)
			}
			script := p.script()
			for _, step := range []string{
				"SLOT_DIR='" + want + "'",
				"chown root:_kiln \"$SLOT_DIR\"",
				"chmod 3770 \"$SLOT_DIR\"",
				// The line and the files every box rewrites are root's.
				"chown -h root:_kiln \"$SLOT_DIR/queue\"",
				"chmod 3770 \"$SLOT_DIR/queue\"",
				"for f in .seq .turn; do",
				// Root never writes or chmods a name a box user could swap:
				// made under its own name, then renamed over it.
				"/queue/.kiln-root.XXXXXX",
				"-f \"$tmp\" \"$SLOT_DIR/queue/$f\"",
				"queue.not-root.",
				"is a user: the shared slots' group would be its own",
				"above the shared slots, is not owned by root",
				"[ ! -L \"$SLOT_DIR\" ]",
				// The operator's boxes still on their own cache are told how
				// to take the same slots.
				"not $SLOT_DIR: migrate them too",
			} {
				if !strings.Contains(script, step) {
					t.Errorf("the script lacks %q", step)
				}
			}
			// The box user and the operator, whose boxes still run as them,
			// both take slots there.
			for _, who := range []string{"$BOX_USER", "$OPERATOR"} {
				var add string
				if goos == "linux" {
					add = "/usr/sbin/usermod -a -G _kiln \"" + who + "\""
				} else {
					add = "/usr/sbin/dseditgroup -o edit -a \"" + who + "\" -t user _kiln"
				}
				if !strings.Contains(script, add) {
					t.Errorf("the script does not add %s to _kiln: want %q", who, add)
				}
			}
		})
	}
}

// A slot directory the operator chose stays theirs: kiln makes no
// directory or group for it.
func TestABoxUserKeepsTheSlotDirectoryItWasGiven(t *testing.T) {
	home := operatorHome(t)
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
	env := baseEnv(home)
	env["KILN_SLOT_DIR"] = "/srv/slots"
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "Developer", "boxes", "app"), env, false, 5*time.Minute)
	p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln-app", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err != nil {
		t.Fatal(err)
	}
	if got := p.daemon.env["KILN_SLOT_DIR"]; got != "/srv/slots" {
		t.Errorf("KILN_SLOT_DIR = %q, want the operator's /srv/slots", got)
	}
	if script := p.script(); strings.Contains(script, "chmod 3770 \"$SLOT_DIR\"") {
		t.Error("the script makes a directory the operator chose")
	}
}

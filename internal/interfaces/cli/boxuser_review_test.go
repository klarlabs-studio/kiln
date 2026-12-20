package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Doctor's fix is a command to paste: the reason comes after it, never
// inside it (review of #283).
func TestDoctorsBoxUserFixIsACommandToPaste(t *testing.T) {
	got := ownUserFix("vorhut", "/srv/vorhut")
	cmd, reason, ok := strings.Cut(got, " (")
	if !ok || cmd != "kiln box install --user auto --dir /srv/vorhut" {
		t.Errorf("fix = %q, want the command first, then the reason", got)
	}
	if !strings.Contains(reason, "_kiln-vorhut") {
		t.Errorf("the reason %q does not name the box's user", reason)
	}
	if got := ownUserFix("vorhut", ""); !strings.HasPrefix(got, "kiln box install --user auto (") {
		t.Errorf("without a directory: %q", got)
	}
}

// A box whose name is too long for --user auto is told a user to name by
// hand, one that is valid, not the auto that would refuse it.
func TestDoctorNamesAUserForABoxTooLongForAuto(t *testing.T) {
	name := strings.Repeat("x", 30)
	got := ownUserFix(name, "/srv/x")
	if strings.Contains(got, "--user auto") {
		t.Fatalf("fix = %q, suggests auto, which refuses this box", got)
	}
	cmd, _, _ := strings.Cut(got, " (")
	fields := strings.Fields(cmd)
	if len(fields) < 5 || fields[3] != "--user" || !boxUserName.MatchString(fields[4]) || !strings.HasPrefix(fields[4], "_kiln-") {
		t.Errorf("fix = %q, want an explicit, valid --user _kiln-…", got)
	}
}

// No two boxes share a uid (ADR 0017): auto refuses a user that already
// runs another installed box, such as Foo's and foo's, which both make
// _kiln-foo (review of #283).
func TestBoxUserAutoRefusesAUserAnotherBoxRunsAs(t *testing.T) {
	home := operatorHome(t)
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"Foo.plist"), daemonPlist("/Users/_kiln-foo/boxes/Foo", "_kiln-foo", "/usr/bin"))

	shell := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "foo"), baseEnv(home), false, 5*time.Minute)
	_, err := newBoxUserPlan(shell, boxUserOptions{User: "auto", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err == nil || !strings.Contains(err.Error(), "_kiln-foo") || !strings.Contains(err.Error(), "Foo") {
		t.Errorf("err = %v, want a refusal naming _kiln-foo and the box Foo that runs as it", err)
	}
	// Its own unit, reinstalled, is not another box.
	other := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "bar"), baseEnv(home), false, 5*time.Minute)
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"bar.plist"), daemonPlist("/Users/_kiln-bar/boxes/bar", "_kiln-bar", "/usr/bin"))
	if _, err := newBoxUserPlan(other, boxUserOptions{User: "auto", Operator: "op", OperatorUID: 501, OperatorHome: home}); err != nil {
		t.Errorf("reinstalling a box on its own user: %v", err)
	}
}

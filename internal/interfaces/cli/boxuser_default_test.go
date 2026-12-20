package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A user per box (ADR 0017): `--user auto` names the box's own user,
// _kiln-<box>, so no two boxes share a uid by default.
func TestBoxUserAutoIsTheBoxsOwnUser(t *testing.T) {
	home := operatorHome(t)
	for name, c := range map[string]struct{ dir, want string }{
		"a plain name":   {"vorhut", "_kiln-vorhut"},
		"a longer one":   {"nox-intelligence", "_kiln-nox-intelligence"},
		"upper case":     {"Lexora", "_kiln-lexora"},
		"odd characters": {"senat.os", "_kiln-senat-os"},
	} {
		t.Run(name, func(t *testing.T) {
			shell := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", c.dir), baseEnv(home), false, 5*time.Minute)
			p, err := newBoxUserPlan(shell, boxUserOptions{User: "auto", Operator: "op", OperatorUID: 501, OperatorHome: home})
			if err != nil {
				t.Fatal(err)
			}
			if p.opts.User != c.want {
				t.Errorf("--user auto = %q, want %q", p.opts.User, c.want)
			}
		})
	}
	// A box name too long for a user name is named by hand.
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", strings.Repeat("x", 30)), baseEnv(home), false, 5*time.Minute)
	_, err := newBoxUserPlan(shell, boxUserOptions{User: "auto", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err == nil || !strings.Contains(err.Error(), "--user auto: the box's name") || !strings.Contains(err.Error(), "at most 31 characters") {
		t.Errorf("a box name too long for a user: err = %v, want one asking for --user", err)
	}
}

// A refused name suggests the box's own user, not a shared one.
func TestARefusedBoxUserSuggestsTheBoxsOwn(t *testing.T) {
	home := operatorHome(t)
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "vorhut"), baseEnv(home), false, 5*time.Minute)
	_, err := newBoxUserPlan(shell, boxUserOptions{User: "root", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err == nil || !strings.Contains(err.Error(), "_kiln-vorhut") || !strings.Contains(err.Error(), "--user auto") {
		t.Errorf("err = %v, want a suggestion of _kiln-vorhut (--user auto)", err)
	}
}

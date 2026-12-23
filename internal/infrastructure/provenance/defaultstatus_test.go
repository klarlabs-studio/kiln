package provenance

import (
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// defaultStatusOn is the status setting of a box cloned from origin, read
// as boot pins the remote: by the operator's URL, never the clone's.
func defaultStatusOn(origin *gittest.Repo) DefaultBranchStatus {
	sys := execx.NewSystem()
	return DefaultBranchStatus{Runner: sys, Remote: remoteref.Remote{Name: "origin", URL: origin.Dir, Runner: sys}}
}

// #200, warden ADR 0015 §2.6: the context a republish's status was posted
// under is the default branch tip's, as the pinned remote names it now:
// never the commit's own, which a pull request from a fork can set to the
// name of another required check, and never the clone's idea of main.
func TestTheStatusSettingIsTheDefaultBranchsNotTheCommits(t *testing.T) {
	origin := gittest.New(t)
	origin.Commit("status on", ".warden.yaml", "status:\n  enabled: true\n  context: warden/gate\n")
	box := origin.Clone(t)
	// The commit under test asks for another check's name.
	box.Commit("a fork's change", ".warden.yaml", "status:\n  enabled: true\n  context: ci / Test\n")

	got, err := defaultStatusOn(origin).DefaultBranchStatusContext(t.Context(), box.Dir, "origin")
	if err != nil || !got.On || got.Context != "warden/gate" {
		t.Fatalf("= %+v, %v; want the default branch's warden/gate, on", got, err)
	}
	if tip := origin.Git("rev-parse", "HEAD"); got.Tip != tip {
		t.Errorf("read from %q, want the default branch's tip %s", got.Tip, tip)
	}
}

// main moved since the box last fetched: its new tip decides, fetched from
// the pinned URL, not from the URL the clone names.
func TestTheDefaultBranchsNewTipIsFetchedFromThePinnedRemote(t *testing.T) {
	origin := gittest.New(t)
	origin.Commit("status on", ".warden.yaml", "status:\n  enabled: true\n")
	box := origin.Clone(t)
	origin.Commit("renamed", ".warden.yaml", "status:\n  enabled: true\n  context: gate / warden\n")
	box.Git("remote", "set-url", "origin", t.TempDir())

	got, err := defaultStatusOn(origin).DefaultBranchStatusContext(t.Context(), box.Dir, "origin")
	if err != nil || !got.On || got.Context != "gate / warden" {
		t.Fatalf("= %+v, %v; want the new tip's context", got, err)
	}
	if tip := origin.Git("rev-parse", "HEAD"); got.Tip != tip {
		t.Errorf("read from %q, want the new tip %s", got.Tip, tip)
	}
}

// Only an explicit status.enabled: true is on, as for the gate's count
// (#343): no config, a config without status:, one that only extends
// another, or status turned off.
func TestADefaultBranchThatDoesNotTurnTheStatusOnIsOff(t *testing.T) {
	for name, config := range map[string]string{
		"no status":    "steps:\n  pre_push: [test]\n",
		"only extends": "extends: ../base.yaml\n",
		"turned off":   "status:\n  enabled: false\n  context: warden/gate\n",
	} {
		t.Run(name, func(t *testing.T) {
			origin := gittest.New(t)
			origin.Commit("config", ".warden.yaml", config)
			box := origin.Clone(t)
			if got, err := defaultStatusOn(origin).DefaultBranchStatusContext(t.Context(), box.Dir, "origin"); err != nil || got.On {
				t.Errorf("on = %v, err = %v; want off", got.On, err)
			}
		})
	}
	origin := gittest.New(t)
	origin.Commit("no config", "app.txt", "a\n")
	box := origin.Clone(t)
	if got, err := defaultStatusOn(origin).DefaultBranchStatusContext(t.Context(), box.Dir, "origin"); err != nil || got.On || got.Context != "warden/gate" {
		t.Errorf("no config: = %+v, %v; want warden/gate, off", got, err)
	}
}

// What kiln cannot establish is an error, never a fallback: no pinned
// remote, a remote that cannot be asked, another remote's name, a config
// kiln cannot parse, a tip whose object was substituted.
func TestADefaultBranchKilnCannotReadIsAnError(t *testing.T) {
	origin := gittest.New(t)
	tip := origin.Commit("status on", ".warden.yaml", "status:\n  enabled: true\n")
	box := origin.Clone(t)
	d := defaultStatusOn(origin)

	if _, err := (DefaultBranchStatus{Runner: execx.NewSystem()}).DefaultBranchStatusContext(t.Context(), box.Dir, "origin"); err == nil {
		t.Error("no pinned remote: no error")
	}
	gone := DefaultBranchStatus{Runner: execx.NewSystem(), Remote: remoteref.Remote{Name: "origin", URL: t.TempDir() + "/gone", Runner: execx.NewSystem()}}
	if _, err := gone.DefaultBranchStatusContext(t.Context(), box.Dir, "origin"); err == nil {
		t.Error("a remote that cannot be asked: no error")
	}
	if _, err := d.DefaultBranchStatusContext(t.Context(), box.Dir, "upstream"); err == nil {
		t.Error("another remote's name: no error")
	}

	broken := gittest.New(t)
	broken.Commit("broken", ".warden.yaml", "status: [\n")
	if _, err := defaultStatusOn(broken).DefaultBranchStatusContext(t.Context(), broken.Clone(t).Dir, "origin"); err == nil {
		t.Error("an unparsable config: no error")
	}

	forged := box.Git("commit-tree", box.Git("rev-parse", tip+"^{tree}"), "-m", "forged, no parents")
	box.Substitute(tip, forged)
	if _, err := d.DefaultBranchStatusContext(t.Context(), box.Dir, "origin"); err == nil {
		t.Error("a substituted tip: no error")
	}
}

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// #224: the tool guard accepts a vendor's signed self-update only for the
// Developer ID teams the operator names. The schedule carries them, from
// the installing shell or from --trust-vendor-team.
func TestBoxInstallTrustsTheVendorTeamsItIsGiven(t *testing.T) {
	t.Setenv("KILN_TOOLGUARD_VENDOR_TEAMS", "9BNSXJN65R")
	a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv()}
	if err := a.trustVendorTeams([]string{"Q6L2SF6YDW", "9BNSXJN65R"}); err != nil {
		t.Fatal(err)
	}
	if got := a.env["KILN_TOOLGUARD_VENDOR_TEAMS"]; got != "9BNSXJN65R,Q6L2SF6YDW" {
		t.Errorf("KILN_TOOLGUARD_VENDOR_TEAMS = %q, want both teams, once each", got)
	}
	for goos, unit := range map[string]string{"darwin": a.plist(), "linux": a.service()} {
		if !strings.Contains(unit, "KILN_TOOLGUARD_VENDOR_TEAMS") || !strings.Contains(unit, "Q6L2SF6YDW") {
			t.Errorf("%s unit does not trust the team:\n%s", goos, unit)
		}
	}
}

func TestBoxInstallRefusesWhatIsNotATeamID(t *testing.T) {
	for _, bad := range []string{"anthropic", "Q6L2SF6YD", "q6l2sf6ydw", "Q6L2SF6YDW;rm"} {
		a := &agent{env: map[string]string{}}
		if err := a.trustVendorTeams([]string{bad}); err == nil {
			t.Errorf("trustVendorTeams(%q) = nil", bad)
		}
	}
	if _, _, code := capture(t, "box", "status", "--trust-vendor-team", "Q6L2SF6YDW"); code != ExitUsage {
		t.Errorf("--trust-vendor-team outside install: exit %d, want %d", code, ExitUsage)
	}
}

// What the guard accepted without an acknowledgement is shown where the
// operator acknowledges, not only in the box log.
func TestAckToolsListsTheVendorUpdatesTheGuardAccepted(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KILN_TOOLGUARD_DIR", dir)
	record := `{"repo":"/srv/boxes/lexora","started":"2026-12-16T21:50:00Z","lasting":true,"dirs":[],
"files":{"/nonexistent/bin/claude":{"self":{"mode":0,"size":0,"mtime":0},"target":{"mode":0,"size":0,"mtime":0},
"resolved":"/nonexistent/claude.app/Contents/MacOS/claude",
"update":{"team":"Q6L2SF6YDW","identifier":"com.anthropic.claude-code","version":"2.1.351",
"cdhash":"fa9dcfb82319002029fef11d8c4793af8a88eb46","at":"2026-12-16T21:51:32Z"}}}}`
	if err := os.WriteFile(filepath.Join(dir, "c7e3d5aa3c02383e.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := capture(t, "box", "ack-tools", "--all")
	if code != ExitOK {
		t.Fatalf("ack-tools: exit %d: %s", code, errOut)
	}
	for _, want := range []string{"vendor update", "/nonexistent/bin/claude", "Q6L2SF6YDW",
		"com.anthropic.claude-code", "2.1.351", "fa9dcfb82319002029fef11d8c4793af8a88eb46", "/srv/boxes/lexora"} {
		if !strings.Contains(out, want) {
			t.Errorf("ack-tools output lacks %q:\n%s", want, out)
		}
	}
}

// #225 and #226 both pin settings into the box unit: the kubeconfig a
// box's trusted runs may use, and the vendor teams the tool guard trusts.
// An install that names both keeps both, in the plist and in the service.
func TestBoxInstallKeepsTheKubeconfigAndTheVendorTeams(t *testing.T) {
	home, _ := operatorKube(t)
	t.Setenv("KILN_TOOLGUARD_VENDOR_TEAMS", "")
	signer := filepath.Join(home, "kiln", "signer.kubeconfig")
	if err := os.MkdirAll(filepath.Dir(signer), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(signer, []byte("current-context: test-signer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := testAgent(t)
	if err := a.useKubeconfig(signer); err != nil {
		t.Fatal(err)
	}
	if err := a.trustVendorTeams([]string{"Q6L2SF6YDW"}); err != nil {
		t.Fatal(err)
	}
	plist, service := a.plist(), a.service()
	for key, value := range map[string]string{
		"KUBECONFIG": signer, execx.KubeconfigOptIn: signer, "KILN_TOOLGUARD_VENDOR_TEAMS": "Q6L2SF6YDW",
	} {
		if !plistHas(plist, key, value) {
			t.Errorf("plist lacks %s=%s:\n%s", key, value, plist)
		}
		if !serviceHas(service, key, value) {
			t.Errorf("service lacks %s=%s:\n%s", key, value, service)
		}
	}
}

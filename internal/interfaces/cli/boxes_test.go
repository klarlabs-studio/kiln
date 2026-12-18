package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// fakeBox makes a box clone of acme/app with one recorded run and installs
// its schedule unit under home, the way `kiln box install` writes it. The
// unit carries a secret in its environment that no output may repeat.
func fakeBox(t *testing.T, home, name, remote string) string {
	t.Helper()
	return fakeBoxCloned(t, home, name, boot.CanonicalRemoteURL(remote), remote)
}

// fakeBoxCloned is fakeBox with the URL its unit records as KILN_REMOTE_URL
// apart from the one its clone's origin says, as an untrusted run can make
// it say (#236). An empty unitURL is a unit from before #220, with none.
func fakeBoxCloned(t *testing.T, home, name, unitURL, cloneURL string) string {
	t.Helper()
	box := gittest.New(t)
	box.Commit("first", "app.txt", "one\n")
	box.Git("remote", "add", "origin", cloneURL)
	if err := store.NewFile(filepath.Join(box.Dir, ".kiln", "state.json")).Save(&run.Run{
		ID: "box-run-1", SHA: strings.Repeat("a", 40), Event: "push", Ref: "refs/heads/main",
		Phase: run.PhaseSucceeded, StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(box.Dir, ".kiln", "box.log"), []byte("tick 1\ntick 2\ntick 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	remoteEntry := ""
	if unitURL != "" {
		remoteEntry = "<key>KILN_REMOTE_URL</key><string>" + unitURL + "</string>"
	}
	label := "de.klarlabs.kiln." + name
	plist := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	unit := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
  <key>Label</key><string>` + label + `</string>
  <key>WorkingDirectory</key><string>` + box.Dir + `</string>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>/usr/bin</string><key>KILN_COSIGN_KEY</key><string>SECRET-COSIGN-REF</string>` + remoteEntry + `</dict>
</dict>
</plist>
`
	if err := os.MkdirAll(filepath.Dir(plist), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
	return box.Dir
}

func TestBoxListFindsInstalledBoxesAndNothingOfTheirEnvironment(t *testing.T) {
	repoWith(t, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	// An origin carrying a token, as some clones have. Built here so the
	// fixture does not read as a committed credential to a scanner.
	tokenURL := "https://x-access-token:" + "SECRET-TOKEN" + "@github.com/acme/app.git"
	dir := fakeBox(t, home, "app", tokenURL)
	// A systemd box, as `kiln box install` writes it on Linux.
	other := gittest.New(t)
	other.Commit("first", "b.txt", "b\n")
	other.Git("remote", "add", "origin", "https://github.com/acme/other.git")
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The unit's environment carries a value no output may repeat. Built
	// from parts so the fixture does not read as a credential to a scanner.
	unitEnv := "Environment=" + "KILN_" + "TOKEN" + "=" + "SECRET-UNIT"
	unit := strings.Join([]string{"[Service]", "Type=oneshot", "WorkingDirectory=" + other.Dir, unitEnv,
		"Environment=GITHUB_REPOSITORY=acme/other", ""}, "\n")
	if err := os.WriteFile(filepath.Join(unitDir, "de.klarlabs.kiln.other.service"), []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}

	out, errOut, code := capture(t, "box", "list", "--json")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	for _, secret := range []string{"SECRET-COSIGN-REF", "SECRET-TOKEN", "SECRET-UNIT", "x-access-token"} {
		if strings.Contains(out+errOut, secret) {
			t.Errorf("box list leaked %s:\n%s", secret, out)
		}
	}
	var boxes []boxInfo
	if err := json.Unmarshal([]byte(out), &boxes); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if len(boxes) != 2 {
		t.Fatalf("boxes = %+v", boxes)
	}
	got := map[string]boxInfo{}
	for _, b := range boxes {
		got[b.Name] = b
	}
	if b := got["app"]; b.Dir != dir || b.Repository != "acme/app" || b.Ledger != filepath.Join(dir, ".kiln", "state.json") {
		t.Errorf("app box = %+v", b)
	}
	if got["other"].Repository != "acme/other" {
		t.Errorf("other box = %+v", got["other"])
	}
}

// The gap this closes: an agent works in a worktree of its own, the box
// records runs in its clone's ledger, and `status` in the worktree saw none.
func TestStatusReadsTheLedgerOfTheBoxWatchingThisRepository(t *testing.T) {
	repo := repoWith(t, "")
	repo.Git("remote", "add", "origin", "https://github.com/acme/app.git")
	home := t.TempDir()
	t.Setenv("HOME", home)
	fakeBox(t, home, "app", "https://github.com/acme/app.git")
	fakeBox(t, home, "unrelated", "https://github.com/acme/unrelated.git")

	if _, _, code := capture(t, "status"); code == ExitOK {
		t.Fatal("precondition: the worktree's own ledger should be empty")
	}
	for _, sel := range []string{"auto", "app"} {
		out, errOut, code := capture(t, "status", "--box", sel, "--json")
		if code != ExitOK || !strings.Contains(out, "box-run-1") {
			t.Errorf("--box %s: code %d, out %s, err %s", sel, code, out, errOut)
		}
	}
	out, _, code := capture(t, "status", "--box", "auto", "--list", "5", "--json")
	if code != ExitOK || !strings.Contains(out, "box-run-1") {
		t.Errorf("--list with --box: code %d\n%s", code, out)
	}
}

func TestStatusRefusesABoxItCannotName(t *testing.T) {
	repo := repoWith(t, "")
	repo.Git("remote", "add", "origin", "https://github.com/acme/app.git")
	home := t.TempDir()
	t.Setenv("HOME", home)
	fakeBox(t, home, "unrelated", "https://github.com/acme/unrelated.git")

	_, errOut, code := capture(t, "status", "--box", "auto")
	if code != ExitConfig || !strings.Contains(errOut, "acme/app") {
		t.Errorf("auto with no matching box: code %d, %s", code, errOut)
	}
	_, errOut, code = capture(t, "status", "--box", "nope")
	if code != ExitConfig || !strings.Contains(errOut, "unrelated") {
		t.Errorf("an unknown box should list the known ones: code %d, %s", code, errOut)
	}
}

func TestBoxLogTailsTheBoxLog(t *testing.T) {
	repo := repoWith(t, "")
	repo.Git("remote", "add", "origin", "https://github.com/acme/app.git")
	home := t.TempDir()
	t.Setenv("HOME", home)
	fakeBox(t, home, "app", "https://github.com/acme/app.git")

	out, errOut, code := capture(t, "box", "log", "--box", "auto", "--lines", "2")
	if code != ExitOK || out != "tick 2\ntick 3\n" {
		t.Errorf("box log: code %d, out %q, err %s", code, out, errOut)
	}
}

// #236: a box was matched by its clone's origin, which the box's untrusted
// runs can rewrite. A box whose clone claims this repository while its unit
// names another is not this repository's box, and a unit that names none
// matches nothing.
func TestABoxIsNamedByItsUnitNotItsClone(t *testing.T) {
	repo := repoWith(t, "")
	repo.Git("remote", "add", "origin", "https://github.com/acme/app.git")
	home := t.TempDir()
	t.Setenv("HOME", home)
	fakeBox(t, home, "app", "https://github.com/acme/app.git")
	fakeBoxCloned(t, home, "planted", "https://github.com/acme/unrelated.git", "https://github.com/acme/app.git")
	fakeBoxCloned(t, home, "old", "", "https://github.com/acme/app.git")

	out, errOut, code := capture(t, "box", "log", "--box", "auto", "--lines", "1")
	if code != ExitOK || out != "tick 3\n" {
		t.Fatalf("--box auto: code %d, out %q, err %s", code, out, errOut)
	}
	out, errOut, code = capture(t, "box", "list", "--json")
	if code != ExitOK {
		t.Fatalf("box list: code %d, %s", code, errOut)
	}
	var boxes []boxInfo
	if err := json.Unmarshal([]byte(out), &boxes); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	want := map[string]string{"app": "acme/app", "planted": "acme/unrelated", "old": ""}
	for _, b := range boxes {
		if b.Repository != want[b.Name] {
			t.Errorf("%s: repository %q, want %q (its unit's)", b.Name, b.Repository, want[b.Name])
		}
	}
}

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// boxKey is the box user's warden fingerprint in these tests.
const boxKey = "0123456789abcdef"

// The unit the script writes pins the box user's own warden key ahead of
// the keys the installed box trusts (ADR 0017): the script fills it in
// once warden has made the key, so the unit as generated holds a mark.
func TestTheBoxUsersUnitPinsItsOwnWardenKey(t *testing.T) {
	home := operatorHome(t)
	for _, goos := range goosList {
		for name, carried := range map[string]string{"with the operator's key": "SHA256:op", "with two keys": "SHA256:op,fedcba9876543210"} {
			t.Run(goos+"/"+name, func(t *testing.T) {
				t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
				env := baseEnv(home)
				if carried != "" {
					env["KILN_TRUSTED_KEYS"] = carried
				}
				shell := installedAgent(t, goos, home, filepath.Join(home, "boxes", "app"), env, false, 5*time.Minute)
				p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln-app", Operator: "op", OperatorUID: 501, OperatorHome: home})
				if err != nil {
					t.Fatal(err)
				}
				want := boxWardenKeyMark + "," + carried
				if got := p.daemon.env["KILN_TRUSTED_KEYS"]; got != want {
					t.Errorf("KILN_TRUSTED_KEYS = %q, want %q", got, want)
				}
				if n := strings.Count(p.unit(), boxWardenKeyMark); n != 1 {
					t.Errorf("the unit holds the key's mark %d times, want once:\n%s", n, p.unit())
				}
				script := p.script()
				key := strings.Index(script, "# 6b.")
				unit := strings.Index(script, "# 7.")
				pin := strings.Index(script, "pin_box_key \"$KILN_TMP/unit\"")
				switch {
				case key < 0 || unit < 0 || pin < 0:
					t.Fatalf("the script lacks the key step or does not pin the unit:\n%s", script)
				case key >= unit || unit >= pin:
					t.Errorf("the key is read at %d, the unit written at %d, pinned at %d: want key, unit, pin", key, unit, pin)
				}
				if strings.Contains(script, "create it as $BOX_USER and add its public key") {
					t.Error("the preflight still asks the owner to pin the key by hand")
				}
			})
		}
	}
}

// keyStep is the script's step 6b for goos, with the box user's commands
// run as the test's own user and its tools at this machine's paths, plus
// the unit pinned the way step 7 pins it.
func keyStep(t *testing.T, goos string) string {
	t.Helper()
	return keyStepWith(t, goos, nil)
}

// keyedPlan is testPlan for a box whose unit trusted a key, with extra
// settings in its unit.
func keyedPlan(t *testing.T, goos string, extra map[string]string) *boxUserPlan {
	t.Helper()
	home := operatorHome(t)
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
	env := baseEnv(home)
	env["KILN_TRUSTED_KEYS"] = "SHA256:op"
	for k, v := range extra {
		env[k] = v
	}
	shell := installedAgent(t, goos, home, filepath.Join(home, "Developer", "boxes", "app"), env, false, 5*time.Minute)
	p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// keyStepWith is keyStep for a box whose unit holds extra settings.
func keyStepWith(t *testing.T, goos string, extra map[string]string) string {
	t.Helper()
	script := keyedPlan(t, goos, extra).script()
	start := strings.Index(script, "# 6b.")
	end := strings.Index(script, "# 7.")
	if start < 0 || end < start {
		t.Fatal("the root script has no warden key step")
	}
	step := script[start:end]
	tl := darwinTools
	if goos == "linux" {
		tl = linuxTools
	}
	sum := "shasum -a 256"
	if _, err := exec.LookPath("sha256sum"); err == nil {
		sum = "sha256sum"
	}
	for from, to := range map[string]string{tl.sed: "sed", tl.mv: "mv", tl.grep: "grep", tl.test: "test", tl.sh: "/bin/sh",
		tl.sha256: sum, tl.mktemp: "mktemp", tl.chmod: "chmod", tl.cat: "cat", tl.mkdir: "mkdir"} {
		step = strings.ReplaceAll(step, from, to)
	}
	return step
}

// fakeWarden writes a warden that prints out to stdout and noise to stderr
// for `key show`, recording its directory and environment.
func fakeWarden(t *testing.T, dir, out string) (bin, record string) {
	t.Helper()
	return fakeWardenExiting(t, dir, out, 0)
}

// fakeWardenExiting is fakeWarden exiting with code after printing.
func fakeWardenExiting(t *testing.T, dir, out string, code int) (bin, record string) {
	t.Helper()
	bin = filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	record = filepath.Join(dir, "record")
	body := "#!/bin/sh\n[ \"$1 $2\" = 'key show' ] || exit 2\n{ pwd; env; echo \"ran=$0\"; } > " + sq(record) + "\n" +
		"echo 'warden: `hooks:` in .warden.yaml is deprecated' >&2\nprintf '%s' " + sq(out) + "\nexit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(filepath.Join(bin, "warden"), []byte(body), 0o700); err != nil { //nolint:gosec // test stub
		t.Fatal(err)
	}
	return bin, record
}

// runKeyStep runs step 6b with warden printing out, then pins a unit that
// holds the mark once, and returns the pinned unit and the step's output.
func runKeyStep(t *testing.T, goos, out string) (unit, said string, err error) {
	t.Helper()
	dir := t.TempDir()
	bin, _ := fakeWarden(t, dir, out)
	return runKeyStepWith(t, goos, dir, bin)
}

// runKeyStepWith is runKeyStep with the warden already in bin under dir.
func runKeyStepWith(t *testing.T, goos, dir, bin string) (unit, said string, err error) {
	t.Helper()
	dest := filepath.Join(dir, "dest")
	if err := os.MkdirAll(dest, 0o750); err != nil {
		t.Fatal(err)
	}
	unitFile := filepath.Join(dir, "unit")
	if err := os.WriteFile(unitFile, []byte("<string>"+boxWardenKeyMark+",SHA256:op</string>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prog := stepPrelude(t) +
		"BOX_USER=_kiln-app\nBOX_HOME=" + sq(filepath.Join(dir, "home")) + "\nDEST=" + sq(dest) + "\n" +
		"BOX_PATH=" + sq(bin+":/usr/bin:/bin") + "\n" + keyStep(t, goos) + "\npin_box_key " + sq(unitFile) + "\n"
	cmd := exec.Command("/bin/sh", "-c", prog)
	cmd.Env = append(os.Environ(), "KILN_TEST_SECRET=leak")
	o, err := cmd.CombinedOutput()
	b, _ := os.ReadFile(unitFile)
	return string(b), string(o), err
}

// The step asks warden, as the box user in its checkout, for the box
// user's key, with nothing of root's environment, and pins only the
// fingerprint: the public key itself and anything else warden prints
// never reach the unit.
func TestTheRootScriptPinsTheFingerprintWardenGivesTheBoxUser(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			unit, said, err := runKeyStep(t, goos, "fingerprint: "+boxKey+"\npublic key:  PUBLICKEYBASE64=\n\nAdd this fingerprint\n")
			if err != nil {
				t.Fatalf("the step failed: %v\n%s", err, said)
			}
			if want := "<string>" + boxKey + ",SHA256:op</string>\n"; unit != want {
				t.Errorf("unit = %q, want %q", unit, want)
			}
			if strings.Contains(unit, "PUBLICKEYBASE64") || strings.Contains(unit, boxWardenKeyMark) {
				t.Errorf("unit = %q", unit)
			}
		})
	}
}

// Warden runs in the box's checkout (it needs a repository) with only HOME
// and the box's PATH: root's environment does not reach it.
func TestTheBoxUsersWardenRunsInItsCheckoutWithItsOwnEnvironment(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			dir := t.TempDir()
			bin, record := fakeWarden(t, dir, "fingerprint: "+boxKey+"\n")
			dest := filepath.Join(dir, "dest")
			if err := os.MkdirAll(dest, 0o750); err != nil {
				t.Fatal(err)
			}
			home := filepath.Join(dir, "home")
			prog := stepPrelude(t) +
				"BOX_USER=_kiln-app\nBOX_HOME=" + sq(home) + "\nDEST=" + sq(dest) + "\n" +
				"BOX_PATH=" + sq(bin+":/usr/bin:/bin") + "\n" + keyStep(t, goos)
			cmd := exec.Command("/bin/sh", "-c", prog)
			cmd.Env = append(os.Environ(), "KILN_TEST_SECRET=leak")
			if o, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the step failed: %v\n%s", err, o)
			}
			rec, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(rec)), "\n")
			if real, _ := filepath.EvalSymlinks(dest); lines[0] != dest && lines[0] != real {
				t.Errorf("warden ran in %s, want the checkout %s", lines[0], dest)
			}
			env := strings.Join(lines[1:], "\n")
			if strings.Contains(env, "KILN_TEST_SECRET") || !strings.Contains(env, "HOME="+home) {
				t.Errorf("warden's environment:\n%s", env)
			}
		})
	}
}

// Anything but exactly one 16-hex fingerprint stops the script before the
// unit is pinned: no key, two keys, another form, a line with more on it.
func TestTheRootScriptStopsWithoutExactlyOneFingerprint(t *testing.T) {
	for name, out := range map[string]string{
		"no key":           "warden: no signing key available\n",
		"two keys":         "fingerprint: " + boxKey + "\nfingerprint: fedcba9876543210\n",
		"upper case":       "fingerprint: 0123456789ABCDEF\n",
		"too long":         "fingerprint: " + boxKey + "0\n",
		"more on the line": "fingerprint: " + boxKey + "/;s/x/y/\n",
		"an SSH form":      "fingerprint: SHA256:abcdefabcdefabcdefabcdefabcdef\n",
	} {
		for _, goos := range goosList {
			t.Run(goos+"/"+name, func(t *testing.T) {
				unit, said, err := runKeyStep(t, goos, out)
				if err == nil || !strings.Contains(said, "die: ") {
					t.Errorf("the step went on: %v\n%s", err, said)
				}
				if !strings.Contains(unit, boxWardenKeyMark) {
					t.Errorf("the unit was changed: %q", unit)
				}
			})
		}
	}
}

// The pin changes a unit only where it holds the key's mark exactly once:
// a unit without it, or with it twice, stops the script unchanged.
func TestThePinStopsOnAUnitWithoutTheMarkOnce(t *testing.T) {
	for name, body := range map[string]string{
		"no mark": "<string>SHA256:op</string>\n",
		"twice":   "<string>" + boxWardenKeyMark + "</string><string>" + boxWardenKeyMark + "</string>\n",
	} {
		for _, goos := range goosList {
			t.Run(goos+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				bin, _ := fakeWarden(t, dir, "fingerprint: "+boxKey+"\n")
				dest := filepath.Join(dir, "dest")
				if err := os.MkdirAll(dest, 0o750); err != nil {
					t.Fatal(err)
				}
				unitFile := filepath.Join(dir, "unit")
				if err := os.WriteFile(unitFile, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				prog := stepPrelude(t) +
					"BOX_USER=_kiln-app\nBOX_HOME=" + sq(filepath.Join(dir, "home")) + "\nDEST=" + sq(dest) + "\n" +
					"BOX_PATH=" + sq(bin+":/usr/bin:/bin") + "\n" + keyStep(t, goos) + "\npin_box_key " + sq(unitFile) + "\n"
				o, err := exec.Command("/bin/sh", "-c", prog).CombinedOutput()
				if err == nil || !strings.Contains(string(o), "die: ") {
					t.Errorf("the pin went on: %v\n%s", err, o)
				}
				if got, _ := os.ReadFile(unitFile); string(got) != body {
					t.Errorf("the unit was changed: %q", got)
				}
			})
		}
	}
}

// vee on the key step: a warden that prints a fingerprint and then fails is
// not trusted for it. Its exit status is checked before anything it said is
// read, and the unit is left as it was.
func TestTheRootScriptStopsWhenWardenFailsAfterPrintingAKey(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			dir := t.TempDir()
			bin, _ := fakeWardenExiting(t, dir, "fingerprint: "+boxKey+"\n", 1)
			unit, said, err := runKeyStepWith(t, goos, dir, bin)
			if err == nil || !strings.Contains(said, "die: ") {
				t.Errorf("the step went on: %v\n%s", err, said)
			}
			if !strings.Contains(unit, boxWardenKeyMark) {
				t.Errorf("the unit was changed: %q", unit)
			}
		})
	}
}

// The script resolves warden once, as the box user on the box's PATH, and
// prints its absolute path and SHA-256 next to the fingerprint, before the
// cutover: what the owner then trusts is named.
func TestTheRootScriptNamesTheWardenItAskedAndItsDigest(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			dir := t.TempDir()
			bin, record := fakeWarden(t, dir, "fingerprint: "+boxKey+"\n")
			_, said, err := runKeyStepWith(t, goos, dir, bin)
			if err != nil {
				t.Fatalf("the step failed: %v\n%s", err, said)
			}
			warden := filepath.Join(bin, "warden")
			b, err := os.ReadFile(warden)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(b)
			digest := hex.EncodeToString(sum[:])
			var line string
			for l := range strings.SplitSeq(said, "\n") {
				if strings.Contains(l, boxKey) {
					line = l
				}
			}
			if !strings.Contains(line, warden) || !strings.Contains(line, digest) {
				t.Errorf("the line naming the key does not name the warden and its SHA-256 (%s, %s):\n%s", warden, digest, said)
			}
			if rec, _ := os.ReadFile(record); !strings.Contains(string(rec), "ran=") {
				t.Errorf("warden did not run:\n%s", rec)
			}
		})
	}
}

// The script's settings carry no variable holding the key's mark: the unit
// is the only place it stands.
func TestTheRootScriptHasNoTrustedKeysVariable(t *testing.T) {
	for _, goos := range goosList {
		script := testPlan(t, goos, operatorHome(t)).script()
		if strings.Contains(script, "\nTRUSTED_KEYS=") {
			t.Errorf("%s: the script still sets TRUSTED_KEYS", goos)
		}
	}
}

// A warden the box user can run but not read cannot be copied, so it has
// no digest to show the owner: the script stops.
func TestTheRootScriptStopsWithoutTheWardensDigest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without read permission")
	}
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			dir := t.TempDir()
			bin, _ := fakeWarden(t, dir, "fingerprint: "+boxKey+"\n")
			if err := os.Chmod(filepath.Join(bin, "warden"), 0o111); err != nil {
				t.Fatal(err)
			}
			unit, said, err := runKeyStepWith(t, goos, dir, bin)
			if err == nil || !strings.Contains(said, "die: ") || !strings.Contains(said, "cannot read") {
				t.Errorf("the step went on, or did not say why: %v\n%s", err, said)
			}
			if !strings.Contains(unit, boxWardenKeyMark) {
				t.Errorf("the unit was changed: %q", unit)
			}
		})
	}
}

// vee kiln-m3-b, 1: a box whose unit trusted no warden key never skipped a
// gate on a note, and moving it must not start that: an approved fork run
// can read the box user's key store on macOS (threat model B2-I2). Its
// unit gets no KILN_TRUSTED_KEYS, the script asks warden for nothing, and
// says why.
func TestABoxThatTrustedNoKeyPinsNoneAfterTheMove(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			p := testPlan(t, goos, operatorHome(t))
			if v, ok := p.daemon.env["KILN_TRUSTED_KEYS"]; ok {
				t.Errorf("the unit gets KILN_TRUSTED_KEYS=%q, want none", v)
			}
			if strings.Contains(p.unit(), boxWardenKeyMark) || strings.Contains(p.unit(), "KILN_TRUSTED_KEYS") {
				t.Errorf("the unit pins a key:\n%s", p.unit())
			}
			script := p.script()
			if strings.Contains(script, "key show") || strings.Contains(script, "pin_box_key \"$KILN_TMP/unit\"") {
				t.Error("the script asks warden for a key it will not pin")
			}
			if !strings.Contains(script, "trusted no warden key") {
				t.Error("the script does not say why it pins no key")
			}
		})
	}
}

// vee kiln-m3-b, 2: the file hashed is the file run. The box user reads
// warden once into a directory root made, which the box user can read and
// not write; the script hashes and runs that copy, never the original
// again. That the original may have been replaced before stays visible as
// the printed checksum.
func TestTheRootScriptRunsTheCopyItHashed(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			dir := t.TempDir()
			bin, record := fakeWarden(t, dir, "fingerprint: "+boxKey+"\n")
			if _, said, err := runKeyStepWith(t, goos, dir, bin); err != nil {
				t.Fatalf("the step failed: %v\n%s", err, said)
			}
			rec, _ := os.ReadFile(record)
			var ran string
			for l := range strings.SplitSeq(string(rec), "\n") {
				if v, ok := strings.CutPrefix(l, "ran="); ok {
					ran = v
				}
			}
			original := filepath.Join(bin, "warden")
			if ran == "" || ran == original {
				t.Fatalf("ran %q, want a copy of %s", ran, original)
			}
			want, _ := os.ReadFile(original)
			got, err := os.ReadFile(ran)
			if err != nil || string(got) != string(want) {
				t.Errorf("the file run is not a copy of warden: %v", err)
			}
			fi, err := os.Stat(ran)
			if err != nil || fi.Mode().Perm() != 0o555 {
				t.Errorf("the copy's mode is %v (%v), want 0555", fi.Mode(), err)
			}
			di, err := os.Stat(filepath.Dir(ran))
			if err != nil || di.Mode().Perm() != 0o755 || filepath.Dir(ran) == bin {
				t.Errorf("the copy's directory %s has mode %v (%v), want a fresh 0755 one", filepath.Dir(ran), di.Mode(), err)
			}
			if ti, err := os.Stat(filepath.Dir(filepath.Dir(ran))); err != nil || ti.Mode().Perm() != 0o700 {
				t.Errorf("the script's temp directory is left open to the box user: %v (%v)", ti.Mode(), err)
			}
		})
	}
}

// vee kiln-m3-b, 3: the warden asked is the one the box is configured with
// (KILN_WARDEN), not whatever 'warden' names on its PATH.
func TestTheRootScriptAsksTheWardenTheBoxIsConfiguredWith(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			dir := t.TempDir()
			bin, _ := fakeWarden(t, dir, "fingerprint: "+boxKey+"\n")
			if err := os.Rename(filepath.Join(bin, "warden"), filepath.Join(bin, "warden-pinned")); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(dir, "dest")
			if err := os.MkdirAll(dest, 0o750); err != nil {
				t.Fatal(err)
			}
			prog := stepPrelude(t) +
				"BOX_USER=_kiln-app\nBOX_HOME=" + sq(filepath.Join(dir, "home")) + "\nDEST=" + sq(dest) + "\n" +
				"BOX_PATH=" + sq(bin+":/usr/bin:/bin") + "\n" + keyStepWith(t, goos, map[string]string{"KILN_WARDEN": "warden-pinned"})
			o, err := exec.Command("/bin/sh", "-c", prog).CombinedOutput()
			if err != nil {
				t.Fatalf("the step failed: %v\n%s", err, o)
			}
			if !strings.Contains(string(o), filepath.Join(bin, "warden-pinned")) {
				t.Errorf("the script did not ask the configured warden:\n%s", o)
			}
		})
	}
}

// stepPrelude is what a script step runs after in these tests: die and
// as_box as the script defines them, the box user's commands run as the
// test's own user, and kiln's temp directory under the test's.
func stepPrelude(t *testing.T) string {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "kiln-migrate")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	return "set -eu\ndie() { echo \"die: $*\"; exit 1; }\nas_box() { \"$@\"; }\nKILN_TMP=" + sq(tmp) + "\n"
}

// vee kiln-m3-c, 2: a KILN_TRUSTED_KEYS of commas and spaces trusts no key,
// as kiln reads it; the box pins none after the move either.
func TestAnEmptyKeyListIsNoTrustedKey(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			p := keyedPlan(t, goos, map[string]string{"KILN_TRUSTED_KEYS": " , ,"})
			if strings.Contains(p.unit(), boxWardenKeyMark) || strings.Contains(p.script(), "key show") {
				t.Errorf("a list of no keys pins the box user's key:\n%s", p.unit())
			}
		})
	}
}

// sshKeyFP is a fingerprint of an SSH key, as warden prints the key a
// checkout's gate signs with when its configuration names one.
var sshKeyFP = "SHA256:" + strings.Repeat("aB3+/", 8) + "xyz"

// vee kiln-m3-c, 3: a checkout whose gate signs with an SSH key pins that
// key's fingerprint, accepted in exactly the form doctor accepts, and the
// unit takes it whole, '/' and '+' included.
func TestTheRootScriptPinsAnSSHKeysFingerprint(t *testing.T) {
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			unit, said, err := runKeyStep(t, goos, "fingerprint: "+sshKeyFP+"\n")
			if err != nil {
				t.Fatalf("the step failed: %v\n%s", err, said)
			}
			if want := "<string>" + sshKeyFP + ",SHA256:op</string>\n"; unit != want {
				t.Errorf("unit = %q, want %q", unit, want)
			}
		})
	}
	for name, fp := range map[string]string{
		"one short":    "SHA256:" + strings.Repeat("A", 42),
		"one long":     "SHA256:" + strings.Repeat("A", 44),
		"a space":      "SHA256:" + strings.Repeat("A", 42) + " ",
		"a pipe":       "SHA256:" + strings.Repeat("A", 42) + "|",
		"another hash": "MD5:" + strings.Repeat("A", 43),
	} {
		t.Run(name, func(t *testing.T) {
			unit, said, err := runKeyStep(t, "darwin", "fingerprint: "+fp+"\n")
			if err == nil || !strings.Contains(said, "die: ") || !strings.Contains(unit, boxWardenKeyMark) {
				t.Errorf("accepted %q: %v\n%s", fp, err, said)
			}
		})
	}
}

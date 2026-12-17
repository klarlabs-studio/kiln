package toolguard

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// #224: Claude Code updated itself during an untrusted run, re-pointing
// ~/.local/bin/claude at a new version, and every box refused trusted runs
// for two hours. Docker Desktop and Ollama did the same a day later. Each
// new binary was signed with the same Developer ID team and identifier as
// the one recorded. That is a vendor update, not a plant.

const (
	anthropic = "Q6L2SF6YDW"
	docker    = "9BNSXJN65R"
)

var claudeCode = Signer{Team: anthropic, Identifier: "com.anthropic.claude-code"}

// fakeCodesign stands in for /usr/bin/codesign. It checks what codesign
// checks, of the file at the path when it reads it: the file's pages and
// sealed blobs against its code directory (with the guard's own parser),
// whether Apple issued a Developer ID signature over that code directory
// (the genuine registry, by cdhash), and the requirement it was given,
// clause by clause. A requirement that leaves a clause out checks less, as
// codesign would.
type fakeCodesign struct {
	mu      sync.Mutex
	genuine map[string]genuineSig
	// verifying runs before the file is read, verified after: the windows
	// a swap around codesign would use.
	verifying, verified func(path string)
	broken              bool
	calls               []string
}

type genuineSig struct {
	signer    Signer
	notarized bool
}

func newFakeCodesign() *fakeCodesign {
	return &fakeCodesign{genuine: map[string]genuineSig{}}
}

// sign registers cdhash as signed by Apple's Developer ID for s, and
// notarized.
func (f *fakeCodesign) sign(cdhash []byte, s Signer) { f.register(cdhash, s, true) }

func (f *fakeCodesign) register(cdhash []byte, s Signer, notarized bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.genuine[hex.EncodeToString(cdhash)] = genuineSig{signer: Signer{Team: s.Team, Identifier: s.Identifier}, notarized: notarized}
}

var (
	reqTeam   = regexp.MustCompile(`certificate leaf\[subject\.OU\] = "([^"]*)"`)
	reqIdent  = regexp.MustCompile(`(?:^|[ (])identifier "([^"]*)"`)
	reqCDHash = regexp.MustCompile(`cdhash H"([0-9a-f]+)"`)
)

func (f *fakeCodesign) Verify(ctx context.Context, path, arch, req string) error {
	f.mu.Lock()
	f.calls = append(f.calls, path)
	before, after, broken := f.verifying, f.verified, f.broken
	f.mu.Unlock()
	if before != nil {
		before(path)
	}
	if after != nil {
		defer after(path)
	}
	if broken {
		return errors.New("codesign: could not run")
	}
	id, err := inspectPath(ctx, path)
	if errors.Is(err, errNotSigned) {
		return errUnsigned
	}
	if err != nil {
		return err
	}
	if arch != id.arch {
		return fmt.Errorf("codesign -a %s: no such slice in %s (it has %s)", arch, path, id.arch)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var g genuineSig
	var known bool
	for _, h := range id.cdhashes {
		if g, known = f.genuine[hex.EncodeToString(h)]; known {
			break
		}
	}
	unmet := !known || !strings.HasPrefix(req, developerIDAnchor)
	if m := reqTeam.FindStringSubmatch(req); m != nil && (!known || m[1] != g.signer.Team) {
		unmet = true
	}
	if m := reqIdent.FindStringSubmatch(req); m != nil && (!known || m[1] != g.signer.Identifier) {
		unmet = true
	}
	if strings.Contains(req, "notarized") && !g.notarized {
		unmet = true
	}
	if pins := reqCDHash.FindAllStringSubmatch(req, -1); pins != nil {
		pinned := false
		for _, p := range pins {
			for _, h := range id.cdhashes {
				pinned = pinned || p[1] == hex.EncodeToString(h)
			}
		}
		unmet = unmet || !pinned
	}
	if unmet {
		return errRequirementUnmet
	}
	return nil
}

func (f *fakeCodesign) verifications() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// claudeFixture is a Claude Code build: Anthropic's, hardened runtime.
func claudeFixture(version string) binFixture {
	return binFixture{ident: claudeCode.Identifier, team: anthropic, flags: csRuntime,
		code: "claude code " + version + ", the program itself"}
}

// claudeBox lays out the update the issue saw: bin/claude ->
// versions/<v>, a user-writable PATH directory, version 2.1.349 signed by
// Anthropic, and a guard that trusts Anthropic's team.
type claudeBox struct {
	bin, versions, link, v1 string
	g                       *Guard
	cs                      *fakeCodesign
	log                     *recordingLog
}

func newClaudeBox(t *testing.T) *claudeBox {
	t.Helper()
	bin, g := box(t)
	versions := filepath.Join(filepath.Dir(bin), "share", "claude", "versions")
	v1 := filepath.Join(versions, "2.1.349")
	cs := newFakeCodesign()
	cs.sign(claudeFixture("2.1.349").put(t, v1), claudeCode)
	link := filepath.Join(bin, "claude")
	symlink(t, v1, link)
	log := &recordingLog{}
	g.Verifier, g.VendorTeams, g.Log = cs, []string{anthropic}, log
	return &claudeBox{bin: bin, versions: versions, link: link, v1: v1, g: g, cs: cs, log: log}
}

// update installs fx as 2.1.350, Apple-signed for signer when signer is
// not nil, and re-points the link at it, as Claude Code's updater does.
func (c *claudeBox) update(t *testing.T, fx binFixture, signer *Signer) string {
	t.Helper()
	v2 := filepath.Join(c.versions, "2.1.350")
	cdhash := fx.put(t, v2)
	if signer != nil {
		c.cs.sign(cdhash, *signer)
	}
	relink(t, v2, c.link)
	return v2
}

func (c *claudeBox) record(t *testing.T) (string, record) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(c.g.StateDir, "*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("records = %q, %v", paths, err)
	}
	rec, err := load(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	return paths[0], rec
}

func ptr(s Signer) *Signer { return &s }

// The acceptance: the target changes to another binary signed by the same
// team and identifier. The run is not failed, trusted runs continue, and
// the log says why and names the team.
func TestAVendorUpdateDuringTheRunIsNotAPlant(t *testing.T) {
	c := newClaudeBox(t)
	if changed := watchAndFinish(t, c.g, func() { c.update(t, claudeFixture("2.1.350"), &claudeCode) }); changed != nil {
		t.Fatalf("Finish = %q, want a vendor update to pass", changed)
	}
	passes(t, c.g)
	if !c.log.said("vendor update", c.link, anthropic, claudeCode.Identifier) {
		t.Errorf("the update of %s was not reported with team %s: %q", c.link, anthropic, c.log.lines())
	}
}

// An updater daemon can as well run after the run finished; the record
// outlives the run. Another box that trusts the team passes too.
func TestAVendorUpdateAfterTheRunFinishedIsNotAPlant(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	other := &Guard{StateDir: c.g.StateDir, PATH: "/usr/bin", Verifier: c.cs, VendorTeams: []string{anthropic}, Log: c.log}
	passes(t, other)
	passes(t, c.g)
	if !c.log.said("vendor update", "team", anthropic) {
		t.Errorf("not reported: %q", c.log.lines())
	}
}

// An accepted update is recorded with the signer codesign verified and
// the cdhash it was pinned to: the new binary is the baseline from then
// on, the signature is checked once, and a later plant over the new
// version is still seen.
func TestAnAcceptedUpdateIsRecorded(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	v2 := c.update(t, claudeFixture("2.1.350"), &claudeCode)
	passes(t, c.g)
	if n := c.cs.verifications(); n != 1 {
		t.Fatalf("verifications = %d, want 1", n)
	}
	_, rec := c.record(t)
	fp := rec.Files[c.link]
	if fp.Resolved != key(v2) || fp.Signer == nil || !fp.Signer.sameVendor(claudeCode) {
		t.Errorf("record of %s = %+v, want it re-recorded at %s, signed %v", c.link, fp, v2, claudeCode)
	}
	if fp.Update == nil || fp.Update.Team != anthropic || len(fp.Update.CDHash) != 40 {
		t.Errorf("record of %s names no accepted update: %+v", c.link, fp.Update)
	}
	passes(t, c.g)
	if got := c.cs.verifications(); got != 1 {
		t.Errorf("verifications = %d after a second check, want 1: the update was not re-recorded", got)
	}
	flipCode(t, v2)
	refuses(t, c.g, c.link)
}

// A vendor binary that is a file in the PATH directory, not a link,
// replaced by its updater with a new file.
func TestAVendorUpdateOfAFileIsNotAPlant(t *testing.T) {
	bin, g := box(t)
	ollama := filepath.Join(bin, "ollama")
	signer := Signer{Team: "3MU9H2V9Y9", Identifier: "ai.ollama.ollama"}
	fx := binFixture{ident: signer.Identifier, team: signer.Team, flags: csRuntime, code: "ollama 0.13, the program"}
	cs := newFakeCodesign()
	cs.sign(fx.put(t, ollama), signer)
	log := &recordingLog{}
	g.Verifier, g.VendorTeams, g.Log = cs, []string{signer.Team}, log
	watchAndFinish(t, g, func() {})
	fx.code = "ollama 0.14, a different program"
	cs.sign(fx.put(t, ollama), signer)
	passes(t, g)
	if !log.said("vendor update", ollama, "3MU9H2V9Y9") {
		t.Errorf("not reported: %q", log.lines())
	}
}

// Everything that is not the same trusted vendor's genuine, notarized,
// hardened binary still refuses, as before #224.
func TestAChangeThatIsNotTheSameVendorsSignedBinaryStillRefuses(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, c *claudeBox){
		"unsigned": func(t *testing.T, c *claudeBox) {
			v2 := filepath.Join(c.versions, "2.1.350")
			exe(t, v2, "planted")
			relink(t, v2, c.link)
		},
		"ad-hoc signed": func(t *testing.T, c *claudeBox) {
			fx := claudeFixture("2.1.350")
			fx.flags |= csAdhoc
			c.update(t, fx, nil)
		},
		"signed by another team": func(t *testing.T, c *claudeBox) {
			fx := claudeFixture("2.1.350")
			fx.team = docker
			c.update(t, fx, ptr(Signer{Team: docker, Identifier: claudeCode.Identifier}))
		},
		"signed by the same team under another identifier": func(t *testing.T, c *claudeBox) {
			fx := claudeFixture("2.1.350")
			fx.ident = "com.anthropic.claude-desktop"
			c.update(t, fx, ptr(Signer{Team: anthropic, Identifier: fx.ident}))
		},
		"naming the team without its Developer ID signature": func(t *testing.T, c *claudeBox) {
			c.update(t, claudeFixture("2.1.350"), nil)
		},
		"genuine, but not notarized": func(t *testing.T, c *claudeBox) {
			fx := claudeFixture("2.1.350")
			v2 := filepath.Join(c.versions, "2.1.350")
			c.cs.register(fx.put(t, v2), claudeCode, false)
			relink(t, v2, c.link)
		},
		"genuine, but without the hardened runtime": func(t *testing.T, c *claudeBox) {
			fx := claudeFixture("2.1.350")
			fx.flags = 0
			c.update(t, fx, &claudeCode)
		},
		"the recorded file rewritten in place": func(t *testing.T, c *claudeBox) {
			flipCode(t, c.v1)
		},
		"a clone of a genuine update with its code changed": func(t *testing.T, c *claudeBox) {
			flipCode(t, c.update(t, claudeFixture("2.1.350"), &claudeCode))
		},
		"a new name, signed by the vendor": func(t *testing.T, c *claudeBox) {
			c.cs.sign(claudeFixture("x").put(t, filepath.Join(c.bin, "git-credential-claude")), claudeCode)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClaudeBox(t)
			changed := watchAndFinish(t, c.g, func() { plant(t, c) })
			if len(changed) == 0 {
				t.Fatalf("Finish = nothing, want the change seen")
			}
			refuses(t, c.g, c.bin)
			if c.log.said("vendor update") {
				t.Errorf("reported as a vendor update: %q", c.log.lines())
			}
		})
	}
}

// A team is trusted only when the operator named it: by default every
// change refuses, as before #224, and the log says what would have let it
// through.
func TestAnUpdateFromATeamTheOperatorDidNotNameRefuses(t *testing.T) {
	c := newClaudeBox(t)
	c.g.VendorTeams = nil
	watchAndFinish(t, c.g, func() { c.update(t, claudeFixture("2.1.350"), &claudeCode) })
	refuses(t, c.g, c.link)
	if !c.log.said("WARN", c.link, anthropic, "KILN_TOOLGUARD_VENDOR_TEAMS") {
		t.Errorf("the untrusted team was not reported: %q", c.log.lines())
	}
	if c.cs.verifications() != 0 {
		t.Errorf("codesign ran for a team nobody trusts")
	}
}

// Records are shared by every box. One box that trusts a team accepts its
// update into the record; a box whose operator did not name the team still
// refuses it.
func TestABoxThatDoesNotTrustTheTeamRefusesAnUpdateAnotherAccepted(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	passes(t, c.g)
	strict := &Guard{StateDir: c.g.StateDir, PATH: "/usr/bin", Verifier: c.cs}
	refuses(t, strict, c.link)
}

// Residual, pinned so that changing it is deliberate (ADR 0014): for a bare
// Mach-O the rule vouches for the signer, not the version. A genuine
// binary of the same vendor and identifier, put there by an untrusted run
// (an older release, or a copy), passes as an update. App bundles are
// held to their version (TestABundleIsNotDowngraded).
func TestAnyGenuineBareBinaryOfTheSameVendorAndIdentifierPasses(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {
		if err := os.Remove(c.link); err != nil {
			t.Fatal(err)
		}
		c.cs.sign(claudeFixture("2.0.0, an old release").put(t, c.link), claudeCode)
	})
	passes(t, c.g)
}

// moveAside renames dir away and puts a new directory in its place holding
// fx at name, Apple-signed: what codesign then reads under that path is
// another file. The returned func undoes it.
func moveAside(t *testing.T, dir, name string, fx binFixture, cs *fakeCodesign) (back func()) {
	t.Helper()
	aside := dir + ".aside"
	if err := os.Rename(dir, aside); err != nil {
		t.Fatal(err)
	}
	cs.sign(fx.put(t, filepath.Join(dir, name)), claudeCode)
	return func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(aside, dir); err != nil {
			t.Fatal(err)
		}
	}
}

// The review's attack, the other way round: the binary is a clone of a
// genuine update with its code changed and its code directory intact, so
// it names Anthropic and has the genuine cdhash. While codesign runs, the
// genuine binary is put at the path through a parent-directory rename;
// afterwards the clone is back, with its own inode and ctime. Only
// checking the clone's own pages against the code directory sees it.
func TestTheCodeCheckedIsTheCodeThatRuns(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	genuine := claudeFixture("2.1.350")
	v2 := c.update(t, genuine, &claudeCode)
	flipCode(t, v2)
	var back func()
	c.cs.verifying = func(string) { back = moveAside(t, c.versions, "2.1.350", genuine, c.cs) }
	c.cs.verified = func(string) { back() }
	refuses(t, c.g, c.link)
}

// codesign must judge the code directory the guard read, not whatever the
// path names when codesign opens it. A self-consistent binary that names
// Anthropic but was never signed by Apple is at the path; a genuine one is
// shown to codesign through a parent-directory rename and the forgery put
// back after. Only the cdhash clause in the requirement sees it.
func TestCodesignIsPinnedToTheCodeDirectoryRead(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	forged := claudeFixture("2.1.350")
	forged.code = "planted, self-consistent, signed by nobody Apple knows"
	c.update(t, forged, nil)
	var back func()
	c.cs.verifying = func(string) { back = moveAside(t, c.versions, "2.1.350", claudeFixture("2.1.350"), c.cs) }
	c.cs.verified = func(string) { back() }
	refuses(t, c.g, c.link)
}

// After codesign, the path is read again: one re-pointed at another file
// while codesign ran is not accepted for the file that was checked.
func TestThePathIsReadAgainAfterCodesign(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	planted := filepath.Join(c.versions, "planted")
	exe(t, planted, "planted")
	c.cs.verified = func(string) { relink(t, planted, c.link) }
	refuses(t, c.g, c.link)
}

// bundleBox is Claude Code laid out as it really is: each version an app
// bundle whose Contents/Info.plist, sealed by the signature, names its
// version. install puts one in place and points the link at it.
func bundleBox(t *testing.T, version string) (*claudeBox, func(v string, fx binFixture, plist []byte) string) {
	t.Helper()
	c := newClaudeBox(t)
	install := func(v string, fx binFixture, plist []byte) string {
		app := filepath.Join(c.versions, "bundles", v, "claude.app", "Contents")
		if err := os.MkdirAll(app, 0o700); err != nil {
			t.Fatal(err)
		}
		if plist == nil {
			plist = plistVersion(v)
		}
		if err := os.WriteFile(filepath.Join(app, "Info.plist"), plist, 0o600); err != nil {
			t.Fatal(err)
		}
		if fx.plist == nil {
			fx.plist = plist
		}
		exePath := filepath.Join(app, "MacOS", "claude")
		c.cs.sign(fx.put(t, exePath), claudeCode)
		relink(t, exePath, c.link)
		return exePath
	}
	install(version, claudeFixture(version), nil)
	return c, install
}

// An app bundle's version is sealed in its Info.plist: an update may keep
// it or raise it, never lower it. Genuine old Claude Code builds sit in
// the box-writable versions directory, so a downgrade is one link away.
func TestABundleIsNotDowngraded(t *testing.T) {
	for name, tc := range map[string]struct {
		to     string
		plist  []byte // the file on disk; nil: the version's own
		sealed []byte // what the signature seals; nil: the file on disk
		passes bool
	}{
		"to a newer version":                {to: "2.1.351", passes: true},
		"to the same version, reinstalled":  {to: "2.1.350", passes: true},
		"to an older version":               {to: "2.1.349"},
		"to an older major":                 {to: "1.9.999"},
		"to a version that is not a number": {to: "2.1.351", plist: plistVersion("2.1.x")},
		"with an Info.plist the seal does not cover": {
			to: "2.1.351", sealed: plistVersion("2.1.349"), plist: plistVersion("2.1.351"),
		},
		"to a bundle without a version": {to: "2.1.351", plist: []byte("<plist><dict></dict></plist>")},
	} {
		t.Run(name, func(t *testing.T) {
			c, install := bundleBox(t, "2.1.350")
			watchAndFinish(t, c.g, func() {})
			fx := claudeFixture(tc.to)
			fx.plist = tc.sealed
			install(tc.to, fx, tc.plist)
			err := c.g.Verify(t.Context())
			if tc.passes && err != nil {
				t.Fatalf("Verify = %v, want the update to pass", err)
			}
			if !tc.passes && err == nil {
				t.Fatalf("Verify passed, want a refusal")
			}
		})
	}
}

// The #226 review's attack, end to end: a universal binary with the
// vendor's genuine plain slice first and a linker-signed slice the kernel
// prefers (arm64e on Apple silicon, x86_64h on Intel). The guard and
// codesign would check the genuine slice; the kernel runs the other.
func TestAnUpdateWithASecondSliceTheKernelPrefersRefuses(t *testing.T) {
	plain, preferred := [2]uint32{cpuArm64, cpuSubtypeARM64All}, [2]uint32{cpuArm64, cpuSubtypeARM64E}
	if hostCPU() == cpuAmd64 {
		plain, preferred = [2]uint32{cpuAmd64, cpuSubtypeX86_64All}, [2]uint32{cpuAmd64, cpuSubtypeX86_64H}
	}
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	genuine := claudeFixture("2.1.350")
	genuine.cpu, genuine.subtype = plain[0], plain[1]
	gb, cdhash := genuine.build()
	c.cs.sign(cdhash, claudeCode)
	evil := binFixture{ident: "a.out", flags: csAdhoc | csLinkerSigned, code: "arm64e-EVIL",
		cpu: preferred[0], subtype: preferred[1]}
	eb, _ := evil.build()
	v2 := filepath.Join(c.versions, "2.1.350")
	if err := os.WriteFile(v2, fatArchs([][2]uint32{plain, preferred}, gb, eb), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	relink(t, v2, c.link)
	refuses(t, c.g, c.link)
	if c.log.said("vendor update") {
		t.Errorf("accepted as a vendor update: %q", c.log.lines())
	}
}

// A lock on a record that another process holds and never lets go (one an
// untrusted run left behind) cannot hang the guard: past a deadline it
// refuses instead.
func TestARecordLockHeldTooLongRefusesInsteadOfHanging(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	path, rec := c.record(t)
	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	unlock, err := lockRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	was := lockWait
	lockWait = 200 * time.Millisecond
	t.Cleanup(func() { lockWait = was })
	done := make(chan error, 2)
	go func() { done <- c.g.Verify(t.Context()) }()
	go func() { done <- rec.write(path) }()
	for range 2 {
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "lock") {
				t.Errorf("with the record locked: %v, want a refusal naming the lock", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the guard hung on a held record lock")
		}
	}
}

// When the check itself cannot run, nothing is accepted.
func TestAFailedSignatureCheckRefuses(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	c.cs.broken = true
	refuses(t, c.g, c.link)
	if !c.log.said("WARN", c.link) {
		t.Errorf("the failed check was not reported: %q", c.log.lines())
	}
}

// Without a signature check (any platform but macOS), every change refuses.
func TestWithoutASignatureCheckAnUpdateRefuses(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	c.g.Verifier = nil
	refuses(t, c.g, c.link)
}

// A recorded binary that was not signed by a team cannot be shown to be
// followed by the same vendor's: it refuses.
func TestAnUnsignedRecordedBinaryCannotBeUpdated(t *testing.T) {
	c := newClaudeBox(t)
	fx := claudeFixture("2.1.349")
	fx.flags |= csAdhoc
	fx.put(t, c.v1)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	refuses(t, c.g, c.link)
}

// Migration: a record taken before #224 names no signer. Such records
// refuse an update as they did, until the next untrusted run or
// `kiln box ack-tools` takes them again, with signers; after that the
// next update passes.
func TestARecordWithoutSignersRefusesAnUpdate(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	path, rec := c.record(t)
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	// Strip the field the way an older kiln wrote the record: absent.
	var generic map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		t.Fatal(err)
	}
	for _, fp := range generic["files"].(map[string]any) {
		delete(fp.(map[string]any), "signer")
	}
	raw, err = json.Marshal(generic)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	passes(t, c.g) // nothing changed: an old record still matches

	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	refuses(t, c.g, c.link)

	if _, err := c.g.Ack(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	passes(t, c.g)
	_, rec = c.record(t)
	if fp := rec.Files[c.link]; fp.Signer == nil || !fp.Signer.sameVendor(claudeCode) {
		t.Fatalf("after ack-tools, record of %s = %+v, want signer %v", c.link, fp, claudeCode)
	}
	v3 := filepath.Join(c.versions, "2.1.351")
	c.cs.sign(claudeFixture("2.1.351").put(t, v3), claudeCode)
	relink(t, v3, c.link)
	passes(t, c.g)
}

// A record re-taken between a check's read and its write (a fork run that
// started meanwhile) is not overwritten with the older one.
func TestAnUpdateDoesNotOverwriteARecordTakenSince(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	path, old := c.record(t)
	c.update(t, claudeFixture("2.1.350"), &claudeCode)
	now, ok, err := fingerprintOf(c.link)
	if err != nil || !ok {
		t.Fatalf("fingerprint: %v %v", ok, err)
	}
	watchRun(t, c.g, old.Repo, true, func() {})
	_, fresh := c.record(t)
	if !fresh.Started.After(old.Started) {
		t.Fatalf("the record was not re-taken: %s, %s", fresh.Started, old.Started)
	}
	if err := persistUpdates(path, old, []update{{path: c.link, was: old.Files[c.link], now: now}}); err != nil {
		t.Fatal(err)
	}
	if _, got := c.record(t); !got.Started.Equal(fresh.Started) {
		t.Errorf("record started %s, want the re-taken record (%s) kept", got.Started, fresh.Started)
	}
}

// What the guard accepted is there to read, not only in the box log.
func TestAcceptedUpdatesAreListed(t *testing.T) {
	c, install := bundleBox(t, "2.1.350")
	watchAndFinish(t, c.g, func() {})
	exePath := install("2.1.351", claudeFixture("2.1.351"), nil)
	passes(t, c.g)
	got, err := c.g.Updates("")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("Updates = %+v, want one", got)
	}
	u := got[0]
	if u.Path != c.link || u.File != key(exePath) || u.Team != anthropic ||
		u.Identifier != claudeCode.Identifier || u.Version != "2.1.351" || u.At.IsZero() || len(u.CDHash) != 40 {
		t.Errorf("Updates[0] = %+v", u)
	}
	if !slices.ContainsFunc(c.log.lines(), func(l string) bool { return strings.Contains(l, "2.1.351") }) {
		t.Errorf("the accepted version was not logged: %q", c.log.lines())
	}
}

// key is the file at path, links followed (on macOS, /var is itself a
// link to /private/var).
func key(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

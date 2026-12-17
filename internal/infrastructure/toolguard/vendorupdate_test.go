package toolguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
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

// signing is how a fixture binary is signed.
type signing int

const (
	// developerID: a valid signature from a Developer ID certificate Apple
	// issued to the team it names.
	developerID signing = iota
	// adHoc: signed without an identity, so it names no team.
	adHoc
	// forged: names a team, but its signature does not verify as that
	// team's Developer ID (a self-signed certificate with the team in its
	// OU, or a binary altered after signing).
	forged
)

// signedFile is a fixture's signature, bound to the bytes it signed: as
// with a real one, rewriting the file breaks it.
type signedFile struct {
	signer Signer
	how    signing
	body   string
}

// fakeSignatures stands in for the platform's code-signing check: each
// fixture file is signed as the test says, and nothing shells out.
type fakeSignatures struct {
	mu    sync.Mutex
	files map[string]signedFile
	// verifying, when set, runs while a file is being verified: the window
	// a swap during the check would use.
	verifying func(path string)
	// broken makes Verify fail as if the check itself could not run.
	broken   bool
	verified []string
}

func newFakeSignatures() *fakeSignatures {
	return &fakeSignatures{files: map[string]signedFile{}}
}

// key is the file at path, links followed: the guard checks the file a
// link resolves to (on macOS, /var is itself a link to /private/var).
func key(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

func (f *fakeSignatures) sign(path string, s Signer, how signing) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[key(path)] = signedFile{signer: s, how: how, body: read(path)}
}

func read(path string) string {
	raw, err := os.ReadFile(path) //nolint:gosec // test fixture
	if err != nil {
		return ""
	}
	return string(raw)
}

func (f *fakeSignatures) Signer(path string) (Signer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sf, ok := f.files[key(path)]
	if !ok || sf.how == adHoc || sf.signer.Team == "" {
		return Signer{}, false
	}
	return sf.signer, true
}

func (f *fakeSignatures) Verify(_ context.Context, path string, want Signer) error {
	f.mu.Lock()
	f.verified = append(f.verified, path)
	sf, ok := f.files[key(path)]
	hook, broken := f.verifying, f.broken
	f.mu.Unlock()
	if hook != nil {
		hook(path)
	}
	switch {
	case broken:
		return errors.New("codesign: could not run")
	case !ok:
		return errUnsigned
	case read(path) != sf.body:
		return errors.New("a sealed resource is missing or invalid")
	case sf.how != developerID || sf.signer != want:
		return errRequirementUnmet
	}
	return nil
}

func (f *fakeSignatures) verifications() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.verified)
}

// claudeBox lays out the update the issue saw: bin/claude ->
// versions/<v>, a user-writable PATH directory, version 1 signed by
// Anthropic.
type claudeBox struct {
	bin, versions, link, v1 string
	g                       *Guard
	sigs                    *fakeSignatures
	log                     *recordingLog
}

func newClaudeBox(t *testing.T) *claudeBox {
	t.Helper()
	bin, g := box(t)
	versions := filepath.Join(filepath.Dir(bin), "share", "claude", "versions")
	v1 := filepath.Join(versions, "2.1.349")
	exe(t, v1, "claude 2.1.349")
	link := filepath.Join(bin, "claude")
	symlink(t, v1, link)
	sigs := newFakeSignatures()
	sigs.sign(v1, claudeCode, developerID)
	log := &recordingLog{}
	g.Signatures, g.Log = sigs, log
	return &claudeBox{bin: bin, versions: versions, link: link, v1: v1, g: g, sigs: sigs, log: log}
}

// update installs a new version signed as given and re-points the link at
// it, as Claude Code's updater does.
func (c *claudeBox) update(t *testing.T, s Signer, how signing) string {
	t.Helper()
	v2 := filepath.Join(c.versions, "2.1.350")
	exe(t, v2, "claude 2.1.350")
	c.sigs.sign(v2, s, how)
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

// The acceptance: the target changes to another binary signed by the same
// team and identifier. The run is not failed, trusted runs continue, and
// the log says why and names the team.
func TestAVendorUpdateDuringTheRunIsNotAPlant(t *testing.T) {
	c := newClaudeBox(t)
	if changed := watchAndFinish(t, c.g, func() { c.update(t, claudeCode, developerID) }); changed != nil {
		t.Fatalf("Finish = %q, want a vendor update to pass", changed)
	}
	passes(t, c.g)
	if !c.log.said("vendor update", c.link, anthropic, claudeCode.Identifier) {
		t.Errorf("the update of %s was not reported with team %s: %q", c.link, anthropic, c.log.lines())
	}
}

// The update in the issue landed while the run was in progress, but an
// updater daemon can as well run after it; the record outlives the run.
// Another box, reading the same record, passes too.
func TestAVendorUpdateAfterTheRunFinishedIsNotAPlant(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeCode, developerID)
	other := &Guard{StateDir: c.g.StateDir, PATH: "/usr/bin", Signatures: c.sigs, Log: c.log}
	passes(t, other)
	passes(t, c.g)
	if !c.log.said("vendor update", "team", anthropic) {
		t.Errorf("not reported: %q", c.log.lines())
	}
}

// An accepted update is recorded: the new binary is the baseline from then
// on, so the signature is checked once, not on every trusted run, and a
// later plant over the new version is still seen.
func TestAnAcceptedUpdateIsRecorded(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	v2 := c.update(t, claudeCode, developerID)
	passes(t, c.g)
	n := c.sigs.verifications()
	if n != 1 {
		t.Fatalf("verifications = %d, want 1", n)
	}
	_, rec := c.record(t)
	fp := rec.Files[c.link]
	if fp.Resolved != key(v2) || fp.Signer == nil || *fp.Signer != claudeCode {
		t.Errorf("record of %s = %+v, want it re-recorded at %s, signed %v", c.link, fp, v2, claudeCode)
	}
	passes(t, c.g)
	if got := c.sigs.verifications(); got != n {
		t.Errorf("verifications = %d after a second check, want %d: the update was not re-recorded", got, n)
	}
	exe(t, v2, "planted over 2.1.350, longer")
	refuses(t, c.g, c.link)
}

// A vendor binary that is a file in the PATH directory, not a link, and is
// replaced by its updater with a new file.
func TestAVendorUpdateOfAFileIsNotAPlant(t *testing.T) {
	bin, g := box(t)
	ollama := filepath.Join(bin, "ollama")
	exe(t, ollama, "ollama 0.13")
	sigs := newFakeSignatures()
	signer := Signer{Team: "3MU9H2V9Y9", Identifier: "ai.ollama.ollama"}
	sigs.sign(ollama, signer, developerID)
	log := &recordingLog{}
	g.Signatures, g.Log = sigs, log
	watchAndFinish(t, g, func() {})
	tmp := ollama + ".new"
	exe(t, tmp, "ollama 0.14, a different length")
	if err := os.Rename(tmp, ollama); err != nil {
		t.Fatal(err)
	}
	sigs.sign(ollama, signer, developerID)
	passes(t, g)
	if !log.said("vendor update", ollama, "3MU9H2V9Y9") {
		t.Errorf("not reported: %q", log.lines())
	}
}

// Everything that is not the same vendor's validly signed binary still
// refuses, as before #224.
func TestAChangeThatIsNotTheSameVendorsSignedBinaryStillRefuses(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, c *claudeBox){
		"unsigned": func(t *testing.T, c *claudeBox) {
			v2 := filepath.Join(c.versions, "2.1.350")
			exe(t, v2, "planted")
			relink(t, v2, c.link)
		},
		"ad-hoc signed": func(t *testing.T, c *claudeBox) {
			c.update(t, claudeCode, adHoc)
		},
		"signed by another team": func(t *testing.T, c *claudeBox) {
			c.update(t, Signer{Team: docker, Identifier: claudeCode.Identifier}, developerID)
		},
		"signed by the same team under another identifier": func(t *testing.T, c *claudeBox) {
			c.update(t, Signer{Team: anthropic, Identifier: "com.anthropic.claude-desktop"}, developerID)
		},
		"naming the team without its Developer ID signature": func(t *testing.T, c *claudeBox) {
			c.update(t, claudeCode, forged)
		},
		"the recorded file rewritten in place": func(t *testing.T, c *claudeBox) {
			exe(t, c.v1, "planted, longer than claude 2.1.349")
		},
		"a new name, signed by the vendor": func(t *testing.T, c *claudeBox) {
			other := filepath.Join(c.bin, "git-credential-claude")
			exe(t, other, "signed, but never recorded")
			c.sigs.sign(other, claudeCode, developerID)
		},
		"the new version rewritten after it was signed": func(t *testing.T, c *claudeBox) {
			v2 := c.update(t, claudeCode, developerID)
			exe(t, v2, "planted into the signed 2.1.350")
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

// Residual, pinned so that changing it is deliberate (ADR 0012): the rule
// vouches for the signer, not the version. A genuine binary of the same
// vendor and identifier, put there by an untrusted run (an older release,
// or a copy), passes as an update.
func TestAnyGenuineBinaryOfTheSameVendorAndIdentifierPasses(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {
		if err := os.Remove(c.link); err != nil {
			t.Fatal(err)
		}
		exe(t, c.link, "a genuine claude 2.0.0, copied")
		c.sigs.sign(c.link, claudeCode, developerID)
	})
	passes(t, c.g)
}

// The file checked is the file recorded: a swap while the signature is
// checked (a genuine binary in place for codesign, a plant once it is done)
// is never accepted.
func TestASwapWhileTheSignatureIsCheckedRefuses(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	v2 := c.update(t, claudeCode, developerID)
	var once sync.Once
	c.sigs.verifying = func(path string) {
		if path == key(v2) {
			once.Do(func() { exe(t, v2, "planted once codesign has read it") })
		}
	}
	refuses(t, c.g, c.link)
}

// When the check itself cannot run, nothing is accepted.
func TestAFailedSignatureCheckRefuses(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeCode, developerID)
	c.sigs.broken = true
	refuses(t, c.g, c.link)
	if !c.log.said("WARN", c.link) {
		t.Errorf("the failed check was not reported: %q", c.log.lines())
	}
}

// Without a signature check (any platform but macOS), every change refuses.
func TestWithoutASignatureCheckAnUpdateRefuses(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeCode, developerID)
	c.g.Signatures = nil
	refuses(t, c.g, c.link)
}

// A recorded binary that was not signed by a team cannot be shown to be
// followed by the same vendor's: it refuses.
func TestAnUnsignedRecordedBinaryCannotBeUpdated(t *testing.T) {
	c := newClaudeBox(t)
	c.sigs.sign(c.v1, claudeCode, adHoc)
	watchAndFinish(t, c.g, func() {})
	c.update(t, claudeCode, developerID)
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

	c.update(t, claudeCode, developerID)
	refuses(t, c.g, c.link)

	if _, err := c.g.Ack(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	passes(t, c.g)
	_, rec = c.record(t)
	if fp := rec.Files[c.link]; fp.Signer == nil || *fp.Signer != claudeCode {
		t.Fatalf("after ack-tools, record of %s = %+v, want signer %v", c.link, fp, claudeCode)
	}
	v3 := filepath.Join(c.versions, "2.1.351")
	exe(t, v3, "claude 2.1.351")
	c.sigs.sign(v3, claudeCode, developerID)
	relink(t, v3, c.link)
	passes(t, c.g)
}

// A record re-taken between a check's read and its write (a fork run that
// started meanwhile) is not overwritten with the older one.
func TestAnUpdateDoesNotOverwriteARecordTakenSince(t *testing.T) {
	c := newClaudeBox(t)
	watchAndFinish(t, c.g, func() {})
	path, old := c.record(t)
	c.update(t, claudeCode, developerID)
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

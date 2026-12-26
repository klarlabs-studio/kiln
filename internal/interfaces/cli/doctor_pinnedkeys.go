package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// boxView is this checkout's installed unit, as doctor reads it: the box's
// system unit, which runs it, before a unit in a user's LaunchAgents or
// systemd user directory, which that user could plant.
type boxView struct {
	unit string // "" when no unit of this checkout could be read
	env  map[string]string
	// both: a system unit and a user's unit name this checkout.
	both bool
}

// boxSettings reads this checkout's unit once, for every check that needs
// the box's own settings rather than this shell's.
func (r *doctorReport) boxSettings(deps *boot.Deps) *boxView {
	if r.box != nil {
		return r.box
	}
	find := func(units []string) (string, map[string]string) {
		for _, unit := range units {
			workdir, err := unitWorkdir(unit)
			if err != nil || !sameDir(workdir, deps.Dir) {
				continue
			}
			if env, err := unitEnvironment(unit); err == nil {
				return unit, env
			}
		}
		return "", nil
	}
	home, _ := os.UserHomeDir()
	v := &boxView{}
	sysUnit, sysEnv := find(systemUnits(boxSystemUnitDirs))
	userUnit, userEnv := find(boxUnits(home))
	switch {
	case sysUnit != "":
		v.unit, v.env, v.both = sysUnit, sysEnv, userUnit != ""
	case userUnit != "":
		v.unit, v.env = userUnit, userEnv
	}
	r.box = v
	return v
}

// settings are the box's settings and where doctor read them (#383): its
// installed unit's, else this shell's. Every check that reads a setting a
// unit carries reads it here, so doctor judges what the box runs with, and
// no two checks read different places.
func (r *doctorReport) settings(deps *boot.Deps) (envconfig.Env, string) {
	if v := r.boxSettings(deps); v.unit != "" {
		return envconfig.LoadFrom(func(name string) string { return v.env[name] }), "the box's unit"
	}
	return deps.Env, "this shell"
}

// setting is one raw variable from where settings reads them.
func (r *doctorReport) setting(deps *boot.Deps, name string) (value, from string) {
	if v := r.boxSettings(deps); v.unit != "" {
		return v.env[name], "the box's unit"
	}
	return os.Getenv(name), "this shell"
}

// lookupFunc is os.LookupEnv, or its answer for the box's unit.
type lookupFunc func(name string) (string, bool)

// lookup reads one variable as the box sees it, set or not: from its unit,
// else this shell. Set and empty is not unset (COSIGN_PASSWORD).
func (r *doctorReport) lookup(deps *boot.Deps) lookupFunc {
	if v := r.boxSettings(deps); v.unit != "" {
		return func(name string) (string, bool) { val, ok := v.env[name]; return val, ok }
	}
	return os.LookupEnv
}

// remote is the remote the box pins: boot's, from this shell, or pinned
// again from the box's unit as boot pins it.
func (r *doctorReport) remote(deps *boot.Deps) remoteref.Remote {
	env, from := r.settings(deps)
	if from == "this shell" {
		return deps.Remote
	}
	return boot.PinRemote(deps.Runner, deps.GitRunner, deps.Dir, deps.Pipeline.Watch.Remote, env, false)
}

// lookPath finds a program as the box would: on its unit's PATH, else on
// this shell's.
func (r *doctorReport) lookPath(deps *boot.Deps, name string) (string, error) {
	if v := r.boxSettings(deps); v.unit != "" {
		return lookIn(name, v.env["PATH"])
	}
	return deps.Runner.LookPath(name)
}

// trustedKeys are the keys the box pins and where doctor read them: its
// unit's, else this shell's.
func (v *boxView) trustedKeys(deps *boot.Deps) (keys []string, from string) {
	if v.unit != "" {
		return splitKeys(v.env["KILN_TRUSTED_KEYS"]), "the box's unit"
	}
	return deps.Env.TrustedKeys, "this shell's KILN_TRUSTED_KEYS, not a unit's"
}

// signer is the key the box's warden signs this checkout's gate with: the
// unit's KILN_WARDEN, else warden on the unit's PATH; this shell's warden
// only where no unit could be read, which who says.
func (v *boxView) signer(ctx context.Context, deps *boot.Deps) (fp, who string, err error) {
	if v.unit == "" {
		fp, err = gateSigner(ctx, deps)
		return fp, "this shell's warden, as no unit of this box could be read", err
	}
	name := v.env["KILN_WARDEN"]
	if name == "" {
		name = envconfig.DefaultWarden
	}
	bin, err := lookIn(name, v.env["PATH"])
	if err != nil {
		return "", "", err
	}
	fp, err = signerOf(ctx, deps, bin)
	return fp, "the box's warden, " + bin, err
}

// lookIn finds name as an executable file on path, as the box's unit would
// run it. An absolute name is checked the same way, as exec.LookPath does:
// a missing file, a directory or one without an execute bit is not found.
func lookIn(name, path string) (string, error) {
	if filepath.IsAbs(name) {
		if executableFile(name) {
			return name, nil
		}
		return "", fmt.Errorf("%s is not an executable file", name)
	}
	for dir := range strings.SplitSeq(path, string(os.PathListSeparator)) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		if candidate := filepath.Join(dir, name); executableFile(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s is not on the unit's PATH", name)
}

// executableFile reports whether path is a regular file with an execute bit.
func executableFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// checkPinnedKeys says which of the box's pinned keys (KILN_TRUSTED_KEYS)
// is its own, the key the box's warden signs this checkout's gate with,
// and which are others' (ADR 0017). Run as a box user after its move, that
// names a key pinned while a directory on its PATH could still be
// replaced, so the owner can check the keys again once those directories
// are closed. Keys and warden are the box's installed unit's for this
// checkout (its system unit before a user's), where one can be read, else
// this shell's, which it says; with neither keys nor unit, it says nothing
// was checked. It names public fingerprints only, a full public key by its
// fingerprint, and what warden names only in a fingerprint form. It warns,
// never fails: which keys a box trusts is the owner's choice.
func (r *doctorReport) checkPinnedKeys(ctx context.Context, deps *boot.Deps) {
	v := r.boxSettings(deps)
	if v.both {
		r.note("both a system unit and a user's unit name this checkout: doctor reads the system unit %s, "+
			"which runs the box", v.unit)
	}
	keys, from := v.trustedKeys(deps)
	switch {
	case len(keys) == 0 && v.unit != "":
		r.ok("box %s: its unit pins no warden key, so no note stands in for its gate", boxUnitName(v.unit))
		return
	case len(keys) == 0:
		r.note("pinned warden keys not checked: no unit of this box could be read, and this shell sets no KILN_TRUSTED_KEYS")
		return
	}
	own, who, err := v.signer(ctx, deps)
	if err != nil { // signerOf accepts only a fingerprint form
		r.note("cannot tell which pinned key is this box's own: its warden named no key in a fingerprint form here")
		return
	}
	if v.unit == "" {
		r.note("the box's own key is what %s names", who)
	}
	pinned := false
	for i, entry := range keys {
		fp := pinnedFingerprint(entry)
		switch fp {
		case "":
			r.note("KILN_TRUSTED_KEYS entry %d (%s) is not a warden key or fingerprint kiln can read", i+1, from)
		case own:
			pinned = true
			r.ok("KILN_TRUSTED_KEYS %s (%s): this box's own warden key, the one its gate signs with", fp, from)
		default:
			r.ok("KILN_TRUSTED_KEYS %s (%s): another signer's key, not this box's own: a note it signed "+
				"stands in for this box's gate", fp, from)
		}
	}
	if !pinned {
		r.warn("this box's own warden key %s is not in KILN_TRUSTED_KEYS (%s): the box re-proves "+
			"commits it proved itself", own, from)
	}
}

// splitKeys splits a KILN_TRUSTED_KEYS value as kiln reads it.
func splitKeys(v string) []string {
	var keys []string
	for k := range strings.SplitSeq(v, ",") {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// isSSHKeyFingerprint says whether s is an SSH key fingerprint as
// ssh-keygen prints it: SHA256: and 43 base64 characters without padding.
func isSSHKeyFingerprint(s string) bool {
	rest, ok := strings.CutPrefix(s, "SHA256:")
	if !ok || len(rest) != 43 {
		return false
	}
	return strings.Trim(rest, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/") == ""
}

// pinnedFingerprint is the fingerprint a KILN_TRUSTED_KEYS entry names, in
// the form `warden key show` prints it: a warden fingerprint (16 hex
// digits) or an SSH one (SHA256:…) as it is, a base64 ed25519 public key as
// warden's fingerprint of it, the first 8 bytes of its SHA-256 in hex.
// "" for anything else.
func pinnedFingerprint(entry string) string {
	entry = strings.TrimSpace(entry)
	switch {
	case isWardenFingerprint(entry), isSSHKeyFingerprint(entry):
		return entry
	}
	pub, err := base64.StdEncoding.DecodeString(entry)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// isWardenFingerprint says whether s is warden's own fingerprint form:
// exactly 16 lowercase hex digits.
func isWardenFingerprint(s string) bool {
	if len(s) != 16 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

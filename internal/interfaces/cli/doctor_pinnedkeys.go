package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"strings"

	"go.klarlabs.de/kiln/internal/boot"
)

// checkPinnedKeys says which of the box's pinned keys (KILN_TRUSTED_KEYS)
// is its own, the key warden signs this checkout's gate with, and which
// are others' (ADR 0017). Run as a box user after its move, that names a
// key pinned while a directory on its PATH could still be replaced, so the
// owner can check the keys again once those directories are closed. The
// keys are the box's installed unit's for this checkout, where it can be
// read, else this shell's, which it says; with neither, it says nothing
// was checked. It names public fingerprints only, a full public key by its
// fingerprint, and what warden names only in a fingerprint form. It warns,
// never fails: which keys a box trusts is the owner's choice.
func (r *doctorReport) checkPinnedKeys(ctx context.Context, deps *boot.Deps) {
	keys, from := r.pinnedKeys(deps)
	if from == "" {
		return
	}
	own, err := gateSigner(ctx, deps)
	if err != nil { // gateSigner accepts only a fingerprint form
		r.note("cannot tell which pinned key is this box's own: warden named no key in a fingerprint form here")
		return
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

// pinnedKeys are the keys to check and where they come from: the installed
// unit of the box at this checkout, where one can be read, since after a
// move to a box user the keys live there and not in the shell of whoever
// runs doctor; else this shell's KILN_TRUSTED_KEYS. from is "" when there
// is nothing to check, which it says.
func (r *doctorReport) pinnedKeys(deps *boot.Deps) (keys []string, from string) {
	home, _ := os.UserHomeDir()
	for _, unit := range append(boxUnits(home), systemUnits(boxSystemUnitDirs)...) {
		workdir, err := unitWorkdir(unit)
		if err != nil || !sameDir(workdir, deps.Dir) {
			continue
		}
		env, err := unitEnvironment(unit)
		if err != nil {
			continue
		}
		v := strings.TrimSpace(env["KILN_TRUSTED_KEYS"])
		if v == "" {
			r.ok("box %s: its unit pins no warden key, so no note stands in for its gate", boxUnitName(unit))
			return nil, ""
		}
		return splitKeys(v), "the box's unit"
	}
	if len(deps.Env.TrustedKeys) > 0 {
		return deps.Env.TrustedKeys, "this shell's KILN_TRUSTED_KEYS, not a unit's"
	}
	r.note("pinned warden keys not checked: no unit of this box could be read, and this shell sets no KILN_TRUSTED_KEYS")
	return nil, ""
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

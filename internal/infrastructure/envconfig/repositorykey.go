package envconfig

import (
	"fmt"

	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
)

// VarSigningIdentity names the keychain item holding the box's age identity.
const VarSigningIdentity = "KILN_SIGNING_IDENTITY"

// validateRepositoryKey checks a repository signing key (ADR 0012):
// KILN_COSIGN_KEY=sops://<path>, KILN_SIGNING_IDENTITY=keychain:<box> and
// KILN_SIGNING_KEY_FINGERPRINT=sha256:<hex>, all three or none. The
// fingerprint says which key the box signs with; without it, any key the
// identity opens would do (review S-2).
//
// Refused at boot because the alternative is finding out at a tag, after the
// image is pushed. And because there is no fallback: a sops:// key without an
// identity must not quietly become keyless signing, nor an identity with a
// k8s:// key leave the box reading the cluster it was meant to stop reading.
func (e Env) validateRepositoryKey() error {
	sops := signingkey.IsSopsRef(e.CosignKey)
	if e.SigningIdentity != "" {
		if _, err := signingkey.ParseIdentityRef(e.SigningIdentity); err != nil {
			return err
		}
		if !sops {
			return fmt.Errorf("envconfig: %s is set but KILN_COSIGN_KEY is not a sops:// reference; "+
				"a box signs with a repository key (KILN_COSIGN_KEY=sops://%s) or without an identity, not half of each",
				VarSigningIdentity, signingkey.DefaultPath)
		}
	}
	fps, err := signingkey.ParseFingerprints(e.SigningKeyFingerprint)
	if err != nil {
		return err
	}
	if len(fps) > 0 && !sops {
		return fmt.Errorf("envconfig: %s is set but KILN_COSIGN_KEY is not a sops:// reference; "+
			"it pins a repository key, which only a sops:// box signs with", signingkey.VarKeyFingerprint)
	}
	if !sops {
		return nil
	}
	if _, err := signingkey.ParseKeyRef(e.CosignKey); err != nil {
		return err
	}
	if e.SigningIdentity == "" {
		return fmt.Errorf("envconfig: KILN_COSIGN_KEY is a sops:// reference but %s is unset; "+
			"set it to keychain:<box>, the keychain item holding this box's age identity", VarSigningIdentity)
	}
	if len(fps) == 0 {
		return fmt.Errorf("envconfig: KILN_COSIGN_KEY is a sops:// reference but %s is unset; "+
			"set it to the public-key fingerprint `kiln signing init` printed, so the box signs with that key and no other",
			signingkey.VarKeyFingerprint)
	}
	return nil
}

package envconfig

import "fmt"

// validateSigstore refuses half of a private Sigstore configuration.
//
// The two files are one setting. The signing config says which log to write
// to; the trusted root says which log to believe. cosign checks the entry it
// has just written before it pushes a signature, so a signing config without
// the root fails every publish with "not enough verified log entries", and a
// root without the signing config signs into the public log while the
// operator believes the box is private.
func (e Env) validateSigstore() error {
	switch {
	case e.CosignSigningConfig != "" && e.CosignTrustedRoot == "":
		return fmt.Errorf("private sigstore: KILN_COSIGN_SIGNING_CONFIG set but KILN_COSIGN_TRUSTED_ROOT " +
			"missing; cosign would refuse its own signature against the public root. Set both " +
			"(cosign trusted-root create writes the root)")
	case e.CosignTrustedRoot != "" && e.CosignSigningConfig == "":
		return fmt.Errorf("private sigstore: KILN_COSIGN_TRUSTED_ROOT set but KILN_COSIGN_SIGNING_CONFIG " +
			"missing; signatures would go to the public log. Set both " +
			"(cosign signing-config create writes the config)")
	}
	return nil
}

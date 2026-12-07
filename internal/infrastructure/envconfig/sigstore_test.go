package envconfig

import (
	"strings"
	"testing"
)

func TestLoadReadsAPrivateSigstore(t *testing.T) {
	t.Setenv("KILN_COSIGN_SIGNING_CONFIG", " /etc/kiln/signing_config.json ")
	t.Setenv("KILN_COSIGN_TRUSTED_ROOT", "/etc/kiln/trusted_root.json")

	env := Load()
	if env.CosignSigningConfig != "/etc/kiln/signing_config.json" ||
		env.CosignTrustedRoot != "/etc/kiln/trusted_root.json" {
		t.Errorf("env = %+v", env)
	}
}

// Half of the pair is the failure that reads worst. With a signing config and
// no trusted root, cosign writes the entry to the private log, checks it
// against the public root, and refuses its own signature with "not enough
// verified log entries" — after the image is built and pushed. The other half
// signs into the public log while the box believes it is private.
func TestHalfAPrivateSigstoreIsRefusedAtBoot(t *testing.T) {
	for missing, env := range map[string]Env{
		"KILN_COSIGN_TRUSTED_ROOT":   {CosignSigningConfig: "/etc/kiln/signing_config.json"},
		"KILN_COSIGN_SIGNING_CONFIG": {CosignTrustedRoot: "/etc/kiln/trusted_root.json"},
	} {
		err := env.Validate()
		if err == nil {
			t.Fatalf("%+v passed validation", env)
		}
		if !strings.Contains(err.Error(), missing) {
			t.Errorf("message does not name %s: %v", missing, err)
		}
	}
	both := Env{CosignSigningConfig: "/a.json", CosignTrustedRoot: "/b.json"}
	if err := both.Validate(); err != nil {
		t.Errorf("both set: %v", err)
	}
}

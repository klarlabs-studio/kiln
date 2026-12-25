package cli

import (
	"os"
	"path/filepath"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
)

// A box that publishes images on tags says whether it can prove what an
// earlier run of a tag published (#374): without a way, a retried release
// that stopped halfway is refused.
func TestDoctorSaysWhetherTheBoxCanProveItsReleases(t *testing.T) {
	pub := filepath.Join(t.TempDir(), "cosign.pub")
	if err := os.WriteFile(pub, []byte("-----BEGIN PUBLIC KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	image := config.Pipeline{Publish: []config.Artifact{{Kind: config.KindImage, Image: "ghcr.io/a/api"}}}
	noTags := image
	off := false
	noTags.Watch.Tags = &off
	for _, tc := range []struct {
		name  string
		plan  config.Pipeline
		env   envconfig.Env
		level string
		line  string
	}{
		{"repository key", image, envconfig.Env{CosignKey: "sops://.kiln/signing/cosign.key.sops.json"},
			"ok", "a tag's release is proven with the repository key's committed cosign.pub"},
		{"public key set", image, envconfig.Env{CosignKey: "k8s://signing/cosign-key", CosignPublicKey: pub},
			"ok", "a tag's release is proven with KILN_COSIGN_PUBLIC_KEY=" + pub},
		{"public key missing", image, envconfig.Env{CosignKey: "k8s://signing/cosign-key", CosignPublicKey: pub + ".gone"},
			"FAIL", "KILN_COSIGN_PUBLIC_KEY=" + pub + ".gone cannot be read"},
		{"no public key", image, envconfig.Env{CosignKey: "k8s://signing/cosign-key"},
			"warn", "this box publishes images on tags but cannot prove what an earlier run published"},
		{"keyless", image, envconfig.Env{},
			"warn", "this box publishes images on tags but cannot prove what an earlier run published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r doctorReport
			r.checkReleaseProof(tc.plan, tc.env)
			if !reportHas(r.String(), tc.level, tc.line) {
				t.Errorf("no %q line starting %q:\n%s", tc.level, tc.line, r.String())
			}
		})
	}
	for _, p := range []config.Pipeline{noTags, {}} {
		var r doctorReport
		r.checkReleaseProof(p, envconfig.Env{})
		if r.String() != "" {
			t.Errorf("a box that publishes no image on tags is told:\n%s", r.String())
		}
	}
}

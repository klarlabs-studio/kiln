package envconfig

import (
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/sshkey"
)

// validateWardenSigner refuses a source-summary signer kiln cannot name to
// warden: warden's own key, or an SSH key by absolute path that warden can
// sign with. Warden falls back to its own key, silently, when the SSH key or
// the .pub beside it cannot be read (review of #246, N1), so a mistyped path
// is refused here rather than signing every summary with the wrong key.
func (e Env) validateWardenSigner() error {
	switch strings.ToLower(e.WardenSigner) {
	case "", "local":
		return nil
	case "ssh":
		if strings.TrimSpace(e.WardenSSHKey) == "" {
			return fmt.Errorf("KILN_WARDEN_SIGNER=ssh needs KILN_WARDEN_SSH_KEY, the absolute path of the key " +
				"the repository's gate signs with")
		}
		if _, err := sshkey.Fingerprint(e.WardenSSHKey); err != nil {
			return fmt.Errorf("KILN_WARDEN_SSH_KEY: %w", err)
		}
		return nil
	}
	return fmt.Errorf("KILN_WARDEN_SIGNER: %q is not a signer warden knows: local or ssh", e.WardenSigner)
}

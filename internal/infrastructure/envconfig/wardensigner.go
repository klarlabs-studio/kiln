package envconfig

import (
	"fmt"
	"path/filepath"
	"strings"
)

// validateWardenSigner refuses a source-summary signer kiln cannot name to
// warden: warden's own key, or an SSH key by absolute path.
func (e Env) validateWardenSigner() error {
	switch strings.ToLower(e.WardenSigner) {
	case "", "local":
		return nil
	case "ssh":
		if !filepath.IsAbs(e.WardenSSHKey) {
			return fmt.Errorf("KILN_WARDEN_SIGNER=ssh needs KILN_WARDEN_SSH_KEY, the absolute path of the key "+
				"the repository's gate signs with, got %q", e.WardenSSHKey)
		}
		return nil
	}
	return fmt.Errorf("KILN_WARDEN_SIGNER: %q is not a signer warden knows: local or ssh", e.WardenSigner)
}

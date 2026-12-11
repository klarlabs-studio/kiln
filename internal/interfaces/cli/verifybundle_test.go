package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const bundleRef = "ghcr.io/acme/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"

// --bundle reaches the verifier: refused before cosign runs when the saved
// copy is not the named image, and without a pinned root.
func TestVerifyBundleIsCheckedBeforeCosign(t *testing.T) {
	repoWith(t, "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.json"),
		[]byte(`{"schemaVersion":2,"manifests":[{"digest":"sha256:`+strings.Repeat("2", 64)+`"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out, _, code := capture(t, "verify", "--key", "cosign.pub", "--bundle", dir, bundleRef)
	if code != ExitFailed || !strings.Contains(out, "trusted root") {
		t.Errorf("no root: exit %d\n%s", code, out)
	}
	out, _, code = capture(t, "verify", "--key", "cosign.pub", "--trusted-root", "root.json", "--bundle", dir, bundleRef)
	if code != ExitFailed || !strings.Contains(out, "does not hold") {
		t.Errorf("wrong image: exit %d\n%s", code, out)
	}
}

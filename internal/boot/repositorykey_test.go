package boot

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// A sops:// key is opened by kiln and handed to cosign on fd 3; it is never
// passed to cosign as --key sops://…, which cosign would read as a path, and
// never to goreleaser at all (ADR 0012).
func TestARepositoryKeyIsWiredAsAKeySourceNotACosignReference(t *testing.T) {
	e := env(t)
	e.CosignKey = "sops://" + signingkey.DefaultPath
	e.SigningIdentity = "keychain:armada"
	fp := "sha256:" + strings.Repeat("b", 64)
	e.SigningKeyFingerprint = strings.ToUpper(fp[:6]) + fp[6:]
	runner := execx.NewFake()

	d, ok := buildPublisher(e, runner, obs.Discard(), remoteref.Remote{}, worktree.Filters{}).(*publish.Docker)
	if !ok {
		t.Fatal("not the image publisher")
	}
	if d.SigningKey != "" {
		t.Errorf("SigningKey = %q: cosign would be told to read a sops:// path", d.SigningKey)
	}
	src, ok := d.Keys.(*signingkey.Source)
	if !ok {
		t.Fatalf("Keys = %T", d.Keys)
	}
	kc, ok := src.Identity.(*signingkey.Keychain)
	if src.Path != signingkey.DefaultPath || !ok || kc.Account != "armada" {
		t.Errorf("source = %+v, identity = %+v", src, src.Identity)
	}
	if len(src.Fingerprints) != 1 || src.Fingerprints[0] != fp {
		t.Errorf("Fingerprints = %v, want the pinned %s", src.Fingerprints, fp)
	}

	g, ok := buildReleasePublisher(t.Context(), e, runner, nil, obs.Discard(), worktree.Filters{}).(*publish.Goreleaser)
	if !ok {
		t.Fatal("not the release publisher")
	}
	if !g.RepositoryKey || g.SigningKey != "" {
		t.Errorf("release publisher: RepositoryKey=%v SigningKey=%q", g.RepositoryKey, g.SigningKey)
	}
}

func TestAReferenceKeyIsWiredAsBefore(t *testing.T) {
	e := env(t)
	e.CosignKey = "/etc/kiln/cosign.key"
	d := buildPublisher(e, execx.NewFake(), obs.Discard(), remoteref.Remote{}, worktree.Filters{}).(*publish.Docker)
	if d.SigningKey != "/etc/kiln/cosign.key" || d.Keys != nil {
		t.Errorf("SigningKey = %q, Keys = %v", d.SigningKey, d.Keys)
	}
}

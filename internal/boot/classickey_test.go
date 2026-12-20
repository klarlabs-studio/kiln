package boot

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// warned records the box's warnings.
type warned struct {
	ports.Logger
	lines *[]string
}

func (w warned) Warn(msg string, _ ...any) { *w.lines = append(*w.lines, msg) }

// A repository key encrypted to a classic recipient still signs, and every
// publish that opens it says so in the box's log (#272).
func TestAClassicRepositoryKeyIsWarnedAboutInTheLog(t *testing.T) {
	e := env(t)
	e.CosignKey = "sops://" + signingkey.DefaultPath
	e.SigningIdentity = "keychain:armada"
	var lines []string
	log := warned{Logger: ports.DiscardLogger(), lines: &lines}
	d, ok := buildPublisher(e, execx.NewFake(), log, remoteref.Remote{}, worktree.Filters{}).(*publish.Docker)
	if !ok {
		t.Fatal("not the image publisher")
	}
	src, ok := d.Keys.(*signingkey.Source)
	if !ok || src.Warn == nil {
		t.Fatalf("the key source does not warn: %+v", d.Keys)
	}
	src.Warn("%s is encrypted to classic X25519 recipients", "the key")
	if len(lines) != 1 || !strings.Contains(lines[0], "the key is encrypted to classic X25519 recipients") {
		t.Errorf("log = %q, want the warning, formatted", lines)
	}
}

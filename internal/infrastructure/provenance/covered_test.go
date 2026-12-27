package provenance

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
)

// noHistory is a repository whose history can't be read: a shallow clone.
type noHistory struct{}

func (noHistory) Run(context.Context, execx.Cmd) (execx.Result, error) {
	return execx.Result{}, errors.New("shallow: no history")
}

func (noHistory) LookPath(string) (string, error) { return "git", nil }

// The commit a retired key last signed is covered by itself: no history
// needs reading, so a shallow clone or a long history leaves it decided.
func TestTheLastSignedCommitIsCoveredWithoutItsHistory(t *testing.T) {
	last := strings.Repeat("a", 40)
	ok, err := covered(t.Context(), gitobj.Store{Runner: noHistory{}}, last, last)
	if err != nil || !ok {
		t.Errorf("covered = %v, %v; want covered", ok, err)
	}
	if ok, err := covered(t.Context(), gitobj.Store{Runner: noHistory{}}, strings.Repeat("b", 40), last); ok || err == nil {
		t.Errorf("another commit with no history: %v, %v; want an error", ok, err)
	}
}

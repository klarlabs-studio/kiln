package boot

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/toolguard"
)

// #173: only a directory known not to be a box's keeps its tool guard
// records to itself. Not knowing (no InBox, or one that fails) keeps them
// host-wide.
func TestTheToolGuardIsLocalOnlyOutsideAKnownBox(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	for name, tc := range map[string]struct {
		inBox     func(context.Context, string) (bool, error)
		wantLocal bool
	}{
		"no InBox":          {},
		"a box":             {inBox: func(context.Context, string) (bool, error) { return true, nil }},
		"InBox failed":      {inBox: func(context.Context, string) (bool, error) { return false, errors.New("unreadable") }},
		"outside every box": {inBox: func(context.Context, string) (bool, error) { return false, nil }, wantLocal: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			deps, err := Build(t.Context(), Options{Dir: repo.Dir, Env: &e, Log: obs.Discard(), InBox: tc.inBox})
			if err != nil {
				t.Fatal(err)
			}
			g, ok := deps.Engine.ToolGuard.(*toolguard.Guard)
			if !ok {
				t.Fatalf("ToolGuard = %T", deps.Engine.ToolGuard)
			}
			if got := g.Local != ""; got != tc.wantLocal {
				t.Errorf("Local = %q, want local %v", g.Local, tc.wantLocal)
			}
			if g.Log == nil {
				t.Error("the guard has no logger: relinks would go unsaid")
			}
		})
	}
}

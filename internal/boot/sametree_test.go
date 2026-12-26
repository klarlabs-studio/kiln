package boot

import (
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
)

// ADR 0021 is counted dry by default; KILN_SAME_TREE=off wires nothing.
func TestTheSameTreeCountIsWiredUnlessTurnedOff(t *testing.T) {
	for _, tc := range []struct {
		value string
		wired bool
	}{{"", true}, {"dry", true}, {"off", false}} {
		t.Run(tc.value, func(t *testing.T) {
			repo := gittest.New(t)
			repo.Commit("first", "app.txt", "one\n")
			repo.Write(".kiln.yaml", pipeline)
			e := env(t)
			e.SameTree = tc.value
			deps := build(t, repo.Dir, e)
			if got := deps.Engine.SameTree != nil; got != tc.wired {
				t.Errorf("wired = %v, want %v", got, tc.wired)
			}
		})
	}
}

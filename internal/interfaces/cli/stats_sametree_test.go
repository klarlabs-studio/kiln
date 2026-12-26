package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/runstats"
)

// ADR 0021's dry count is printed with the stats, and in --json, so the
// owner can read it before the reuse is turned on for a box.
func TestStatsShowTheSameTreeCount(t *testing.T) {
	s := runstats.Summary{SameTree: runstats.SameTreeStat{
		Counted: 5, Would: 2, WouldGate: 55 * time.Minute, StoppedBy: map[int]int{1: 2, 4: 1},
	}}
	io, buf := captureIO()
	printStats(io, "", s)
	out := buf.String()
	for _, want := range []string{"same tree", "2 of 5", "55m0s", "condition 1: 2", "condition 4: 1", "counted dry"} {
		if !strings.Contains(out, want) {
			t.Errorf("stats lack %q:\n%s", want, out)
		}
	}

	var got statsJSON
	raw, _ := json.Marshal(toStatsJSON("", s))
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.SameTree.Counted != 5 || got.SameTree.Would != 2 || got.SameTree.WouldGate != "55m0s" ||
		got.SameTree.StoppedBy["4"] != 1 {
		t.Errorf("--json same_tree = %+v", got.SameTree)
	}
}

// No count, no line.
func TestStatsSayNothingWithoutASameTreeCount(t *testing.T) {
	io, buf := captureIO()
	printStats(io, "", runstats.Summary{})
	if strings.Contains(buf.String(), "same tree") {
		t.Errorf("a same-tree line without a count:\n%s", buf.String())
	}
}

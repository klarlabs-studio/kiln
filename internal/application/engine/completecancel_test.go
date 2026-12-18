package engine

import (
	"context"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/checks"
)

// liveChecks records whether each completion was handed a live context.
type liveChecks struct {
	*checks.Recording
	dead []string
}

func (c *liveChecks) Complete(ctx context.Context, name, sha string, conc ports.Conclusion, title, summary string) error {
	if ctx.Err() != nil {
		c.dead = append(c.dead, name)
		return ctx.Err()
	}
	return c.Recording.Complete(ctx, name, sha, conc, title, summary)
}

// Review of #247: a run cancelled because its head moved completed its
// check with the cancelled context, so GitHub never heard and the old
// commit's check stayed "in progress". The completion outlives the run.
func TestACancelledRunStillCompletesItsCheck(t *testing.T) {
	h := newHarness(t)
	c := &liveChecks{Recording: &checks.Recording{}}
	h.engine.Checks = c
	ctx, cancel := context.WithCancel(t.Context())
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		cancel()
		return context.Canceled
	})
	_, _ = h.engine.Execute(ctx, req(t, isolation.EventPullRequest, false, "refs/pull/7/head"))
	if len(c.dead) != 0 {
		t.Errorf("completed %v with a cancelled context: the checks stay in progress", c.dead)
	}
	if _, ok := c.Conclusions(ports.NameProve); !ok {
		t.Error("the prove check was never completed")
	}
}

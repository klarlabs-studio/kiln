package ports

import (
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// RetryRequests are the operator's requests to run a commit again now
// (kiln retry, ADR 0018). Pending gives the ones for repository a box may
// act on, oldest first; Consume records that a run started for one, so it
// is never acted on again.
type RetryRequests interface {
	Pending(repository string, now time.Time) ([]run.RetryRequest, error)
	Consume(id string, now time.Time) error
}

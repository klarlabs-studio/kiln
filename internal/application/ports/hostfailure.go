package ports

import "errors"

// ErrHostFailed reports a gate that failed because the machine under it did:
// the container runtime's disk went read-only, the disk filled, the docker
// daemon could not be reached (#298). It wraps the gate's own failure.
//
// Not a verdict on the commit, like ErrOversubscribed: the run is red, the
// cause is the environment's, and the commit is retried on the usual
// backoff rather than parked for a day as one that failed on its merits.
var ErrHostFailed = errors.New("gate result inconclusive: the build host failed")

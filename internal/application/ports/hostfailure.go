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

// HostFailure is an ErrHostFailed that names its cause: a fixed label such as
// "the disk was full", never a line of the gate's output, which can carry a
// secret (#56). The check shows the cause and nothing the gate printed.
type HostFailure interface {
	error
	HostCause() string
}

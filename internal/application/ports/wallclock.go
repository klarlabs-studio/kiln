package ports

import "errors"

// ErrNoTimeoutSeen marks a gate rejection whose whole output the prover read
// and found no wall-clock symptom in: no timeout, deadline, kill, signal,
// lost worker, memory or refused connection (#304). Load cannot cause such a
// failure, so a rejection marked with it stays the commit's even when the
// machine was oversubscribed. A rejection without the mark, the output
// unread, keeps the old reading: under load it is inconclusive.
var ErrNoTimeoutSeen = errors.New("the gate's output shows no timeout")

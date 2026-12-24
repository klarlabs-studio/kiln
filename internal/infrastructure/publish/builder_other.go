//go:build !unix

package publish

// pidAlive cannot tell here: every leftover counts as alive, so none is
// removed by mistake.
func pidAlive(int) bool { return true }

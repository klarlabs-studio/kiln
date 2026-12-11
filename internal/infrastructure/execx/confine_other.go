//go:build !linux

package execx

// LandlockAvailable is false off Linux: there is no kernel restriction to
// apply, and a worktree is not a sandbox here either.
func LandlockAvailable() bool { return false }

// LandlockABI is 0 off Linux.
func LandlockABI() int { return 0 }

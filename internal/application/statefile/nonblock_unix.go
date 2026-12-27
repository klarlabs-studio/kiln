//go:build unix

package statefile

import "syscall"

// nonBlock opens a pipe without waiting for a writer: the check after the
// open then refuses it.
const nonBlock = syscall.O_NONBLOCK

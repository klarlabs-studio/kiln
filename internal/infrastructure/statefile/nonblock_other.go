//go:build !unix

package statefile

// nonBlock is nothing where an open does not wait on a pipe's writer.
const nonBlock = 0

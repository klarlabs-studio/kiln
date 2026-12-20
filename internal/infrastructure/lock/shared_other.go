//go:build !unix

package lock

import (
	"errors"
	"io/fs"
	"os"
	"time"
)

// ErrUnsafeEntry: see shared_unix.go. Off unix kiln takes no slots at all
// (tryFlock is unimplemented), so nothing here is ever opened.
var ErrUnsafeEntry = errors.New("not a regular file with one link")

var errNoSlotsHere = errors.New("lock: build slots need a unix system")

func sharedDir(string) bool            { return false }
func checkShared(string) error         { return nil }
func fileMode(string) fs.FileMode      { return 0o600 }
func sharedHolder() string             { return "" }
func queueDir(dir string) error        { return os.MkdirAll(dir, 0o750) }
func readEntry(string) ([]byte, error) { return nil, errNoSlotsHere }
func writeEntry(string, []byte) error  { return errNoSlotsHere }

type slotEntry struct {
	*os.File
	mine bool
}

func openEntry(string, int, fs.FileMode) (*slotEntry, error) { return nil, errNoSlotsHere }
func (e *slotEntry) replace([]byte) error                    { return errNoSlotsHere }
func (e *slotEntry) touch(time.Time) error                   { return errNoSlotsHere }

const saltFile = ".salt"

var saltOwner = 0

func sharedSalt(string) ([]byte, error) { return nil, errNoSlotsHere }

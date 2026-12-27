package watch

import (
	"go.klarlabs.de/kiln/internal/infrastructure/statefile"
)

// maxStateFile bounds what a tick's list may hold. The lists are a few
// lines; anything near this is not the box's own.
const maxStateFile = 1 << 20

// writeStateFile replaces path with data the way the run ledger is written:
// a fresh temporary file beside it, synced, then renamed into place. A
// reader never sees a half-written file, two writers never share a
// temporary name, and a link at path is replaced, never written through
// (review of #251). From .kiln down no link is followed (statefile).
func writeStateFile(path string, data []byte) error {
	return statefile.Write(path, data, 0o600)
}

// readStateFile reads the state file at path: no link from .kiln down, no
// pipe, a regular file of at most maxStateFile bytes.
func readStateFile(path string) ([]byte, error) {
	return statefile.Read(path, maxStateFile)
}

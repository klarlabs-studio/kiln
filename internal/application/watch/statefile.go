package watch

import (
	"go.klarlabs.de/kiln/internal/infrastructure/statefile"
)

// writeStateFile replaces path with data the way the run ledger is written:
// a fresh temporary file beside it, synced, then renamed into place. A
// reader never sees a half-written file, two writers never share a
// temporary name, and a link at path is replaced, never written through
// (review of #251). From .kiln down no link is followed (statefile).
func writeStateFile(path string, data []byte) error {
	return statefile.Write(path, data, 0o600)
}

// readStateFile reads the state file at path: no link from .kiln down, no
// pipe, a regular file of at most statefile.MaxSize bytes, the limit
// writeStateFile keeps too.
func readStateFile(path string) ([]byte, error) {
	return statefile.Read(path)
}

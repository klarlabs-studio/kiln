package watch

import (
	"fmt"
	"os"
	"path/filepath"
)

// writeStateFile replaces path with data the way the run ledger is written
// (store.go): a fresh temporary file beside it, synced, then renamed into
// place. A reader never sees a half-written file, two writers never share a
// temporary name, and a link at path or beside it is replaced, never written
// through (review of #251).
func writeStateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	// After the rename the name is gone and this is a no-op; on any early
	// return it removes the debris.
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

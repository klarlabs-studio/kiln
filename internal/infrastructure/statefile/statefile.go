// Package statefile reads, replaces and removes the box's own state files:
// the run ledger and the lists a tick leaves for kiln status.
//
// A build can write in the box's directory. So from the box's state folder,
// .kiln, down to the file, no name is followed when it is a link: a link
// there is refused, never written through, read through or removed
// through. The folders above .kiln are the operator's, named by the box's
// configuration, and are taken as they are. A path with no .kiln in it (a
// ledger the operator placed elsewhere) is anchored at its own folder: only
// the file itself is never followed.
//
// A read opens without waiting on a pipe, takes only a regular file and
// at most a stated size.
package statefile

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

// StateDir is the name of the box's state folder.
const StateDir = ".kiln"

// ErrNotStateFile is a name below the anchor that is a link, or not the
// kind of entry it should be (a folder, or a regular file), or a file over
// its size limit.
var ErrNotStateFile = errors.New("not a plain state file")

// Read returns the content of the state file at path, at most limit bytes.
// A missing file is fs.ErrNotExist.
func Read(path string, limit int64) ([]byte, error) {
	base, dirs, name, err := split(path)
	if err != nil {
		return nil, err
	}
	data, err := read(base, dirs, name, limit)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// Write replaces the state file at path with data, the way the run ledger
// has always been written: a fresh temporary file beside it, synced, given
// perm, then renamed into place. A missing folder from .kiln down is made.
func Write(path string, data []byte, perm fs.FileMode) error {
	base, dirs, name, err := split(path)
	if err != nil {
		return err
	}
	if err := write(base, dirs, name, data, perm); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// Remove removes the state file at path. A missing file is fs.ErrNotExist.
func Remove(path string) error {
	base, dirs, name, err := split(path)
	if err != nil {
		return err
	}
	if err := remove(base, dirs, name); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// plainName refuses a name that is not one plain entry of a folder: empty,
// "." or "..", or holding a separator. split only hands out such names;
// each function that joins or opens one checks it again itself.
func plainName(name string) error {
	if name == "" || name == "." || name == ".." || !filepath.IsLocal(name) || filepath.Base(name) != name ||
		strings.ContainsRune(name, '/') || strings.ContainsRune(name, filepath.Separator) {
		return fmt.Errorf("%q: %w", name, ErrNotStateFile)
	}
	return nil
}

// split anchors path: base is the folder above the last .kiln in it, dirs
// the folders from .kiln down, name the file's own name.
func split(path string) (base string, dirs []string, name string, err error) {
	clean := filepath.Clean(path)
	name = filepath.Base(clean)
	if name == StateDir || name == "." || name == ".." || name == string(filepath.Separator) {
		return "", nil, "", fmt.Errorf("%s: %w", path, ErrNotStateFile)
	}
	parent := filepath.Dir(clean)
	parts := strings.Split(parent, string(filepath.Separator))
	at := -1
	for i, p := range parts {
		if p == StateDir {
			at = i
		}
	}
	if at < 0 {
		return parent, nil, name, nil
	}
	base = strings.Join(parts[:at], string(filepath.Separator))
	switch {
	case base == "" && filepath.IsAbs(clean):
		base = string(filepath.Separator)
	case base == "":
		base = "."
	}
	return base, parts[at:], name, nil
}

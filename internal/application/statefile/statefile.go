// Package statefile reads, replaces and removes the box's own state files:
// the run ledger and the lists a tick leaves for kiln status.
//
// A build can write in the box's directory. So from the box's state folder,
// .kiln, down to the file, no name is used when it is a link: a link there
// is refused, never written through, read through or removed through. The
// folders above .kiln are the operator's, named by the box's configuration,
// and are taken as they are (and made when missing). A path with no .kiln
// in it (a ledger the operator placed elsewhere) is anchored at its own
// folder: only the file itself is never a link.
//
// Every step goes through os.Root, which never leaves the folder it was
// opened on, and each entry is checked after it is opened: the entry at
// the name is no link, and is the very file or folder that was opened.
// A read never waits on anything but a regular file. Reading and writing
// share one limit, MaxSize: what Write took, Read gives back.
package statefile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// StateDir is the name of the box's state folder.
const StateDir = ".kiln"

// MaxSize is the most a state file may hold, read or written. The largest
// is the baseline, which counts every pull ref a repository ever had, and
// the ledger, which keeps MaxRuns runs: each far below this.
const MaxSize = 64 << 20

var (
	// ErrNotStateFile is a name from .kiln down that is a link, or not the
	// kind of entry it should be (a folder, or a regular file).
	ErrNotStateFile = errors.New("not a plain state file")
	// ErrTooLarge is a state file over MaxSize.
	ErrTooLarge = fmt.Errorf("larger than a state file may be (%d MiB)", MaxSize>>20)
)

// Read returns the content of the state file at path, at most MaxSize
// bytes. A missing file is fs.ErrNotExist.
func Read(path string) ([]byte, error) { return ReadLimit(path, MaxSize) }

// ReadLimit is Read for a file with a smaller limit of its own (never more
// than MaxSize): what Write refuses above it, Read does not take.
func ReadLimit(path string, limit int64) ([]byte, error) {
	data, err := read(path, min(limit, MaxSize))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// Write replaces the state file at path with data: a fresh temporary file
// beside it, synced, given perm, then renamed into place. A missing folder
// is made, the operator's as before and the ones from .kiln down.
func Write(path string, data []byte, perm fs.FileMode) error {
	return WriteLimit(path, data, perm, MaxSize)
}

// WriteLimit is Write for a file with a smaller limit of its own (never
// more than MaxSize).
func WriteLimit(path string, data []byte, perm fs.FileMode, limit int64) error {
	if int64(len(data)) > min(limit, MaxSize) {
		return fmt.Errorf("replace %s: %w", path, ErrTooLarge)
	}
	if err := write(path, data, perm); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// Remove removes the state file at path. A missing file is fs.ErrNotExist.
func Remove(path string) error {
	if err := remove(path); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// openTries is how often a read opens the file again when another writer
// replaced it between the open and the check, as every write here does.
const openTries = 3

// afterOpen, when a test sets it, runs between a read's open and its check.
var afterOpen func(name string)

func read(path string, limit int64) ([]byte, error) {
	dir, name, err := openFolder(path, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	for try := 1; ; try++ {
		data, err := readOnce(dir, name, limit)
		if !errors.Is(err, errReplaced) {
			return data, err
		}
		if try == openTries {
			return nil, fmt.Errorf("%s: replaced on every one of %d reads: %w", name, openTries, ErrNotStateFile)
		}
	}
}

// errReplaced is a file that is no link but not the one opened: another
// writer renamed a new one into place. The read opens again.
var errReplaced = errors.New("replaced while read")

func readOnce(dir *os.Root, name string, limit int64) ([]byte, error) {
	f, err := dir.OpenFile(name, os.O_RDONLY|nonBlock, 0)
	if err != nil {
		return nil, linkOr(dir, name, err)
	}
	defer func() { _ = f.Close() }()
	if afterOpen != nil {
		afterOpen(name)
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	switch err := same(dir, name, info); {
	case errors.Is(err, errNotSame):
		return nil, errReplaced
	case err != nil:
		return nil, err
	}
	// A regular file with another name elsewhere (a hard link) is no
	// plain state file either.
	if !info.Mode().IsRegular() || links(info) > 1 {
		return nil, fmt.Errorf("%s: %w", name, ErrNotStateFile)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s: %w", name, ErrTooLarge)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: %w", name, ErrTooLarge)
	}
	return data, nil
}

func write(path string, data []byte, perm fs.FileMode) error {
	dir, name, err := openFolder(path, true)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	var salt [8]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return err
	}
	// A fixed length, whatever the file's own name: a name near the
	// system's limit is still written.
	tmp := ".kiln-state-" + hex.EncodeToString(salt[:])
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm.Perm())
	if err != nil {
		return err
	}
	// After the rename the name is gone and this is a no-op; on any early
	// return it removes the debris.
	defer func() { _ = dir.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	// fsync before rename: a rename orders, it does not make durable.
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	// The umask may have narrowed perm at the open; a state file has
	// exactly perm.
	if err := f.Chmod(perm.Perm()); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// The rename replaces a link at name; it never writes through one.
	return dir.Rename(tmp, name)
}

func remove(path string) error {
	dir, name, err := openFolder(path, false)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	entry, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	// A file, or a link at name removed as itself, never what it names;
	// anything else there is not the box's state file.
	if !entry.Mode().IsRegular() && entry.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s: %w", name, ErrNotStateFile)
	}
	return dir.Remove(name)
}

// openFolder opens the folder that holds path's file, and returns it with
// the file's name: the anchor as given (made when create says so), then
// each folder from .kiln down, each checked to be no link.
func openFolder(path string, create bool) (*os.Root, string, error) {
	base, dirs, name, err := split(path)
	if err != nil {
		return nil, "", err
	}
	if create {
		// The operator's own folders: made as they always were.
		if err := os.MkdirAll(base, 0o750); err != nil {
			return nil, "", err
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", err
	}
	for _, d := range dirs {
		next, err := openSub(root, d, create)
		_ = root.Close()
		if err != nil {
			return nil, "", err
		}
		root = next
	}
	return root, name, nil
}

// openSub opens folder d of root, made when create says so, and checks
// that the entry at d is a folder, no link, and the one opened.
func openSub(root *os.Root, d string, create bool) (*os.Root, error) {
	if err := plainName(d); err != nil {
		return nil, err
	}
	if create {
		if err := root.Mkdir(d, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	sub, err := root.OpenRoot(d)
	if err != nil {
		return nil, linkOr(root, d, err)
	}
	info, err := sub.Stat(".")
	if err == nil {
		err = same(root, d, info)
	}
	if errors.Is(err, errNotSame) {
		err = fmt.Errorf("%s: %w", d, ErrNotStateFile)
	}
	if err != nil {
		_ = sub.Close()
		return nil, err
	}
	return sub, nil
}

// same checks that the entry at name in dir is no link, and is the file
// or folder that was opened. A link is ErrNotStateFile; another entry
// that is no link is errNotSame: what was opened went through a link, or
// was replaced after the open.
func same(dir *os.Root, name string, opened fs.FileInfo) error {
	entry, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	switch {
	case entry.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s: %w", name, ErrNotStateFile)
	case !os.SameFile(entry, opened):
		return errNotSame
	}
	return nil
}

// errNotSame is an entry that is no link and not the one opened.
var errNotSame = errors.New("not the entry opened")

// linkOr names a failed open of a link as ErrNotStateFile (os.Root
// refuses one that leaves the folder), and keeps any other error.
func linkOr(dir *os.Root, name string, err error) error {
	if entry, lerr := dir.Lstat(name); lerr == nil && entry.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s: %w", name, ErrNotStateFile)
	}
	return err
}

// plainName refuses a name that is not one plain entry of a folder: empty,
// "." or "..", or holding a separator.
func plainName(name string) error {
	if name == "" || name == "." || name == ".." || !filepath.IsLocal(name) || filepath.Base(name) != name ||
		strings.ContainsRune(name, '/') || strings.ContainsRune(name, filepath.Separator) {
		return fmt.Errorf("%q: %w", name, ErrNotStateFile)
	}
	return nil
}

// split anchors path: base is the folder above the last .kiln in it, dirs
// the folders from .kiln down, name the file's own name. The path is not
// cleaned: the operator's part is the system's to resolve, a link followed
// by ".." included, and from .kiln down every name must be plain.
func split(path string) (base string, dirs []string, name string, err error) {
	sep := string(filepath.Separator)
	parts := strings.Split(path, sep)
	name = parts[len(parts)-1]
	if err := plainName(name); err != nil || name == StateDir {
		return "", nil, "", fmt.Errorf("%s: %w", path, ErrNotStateFile)
	}
	parent := parts[:len(parts)-1]
	at := len(parent)
	for i, p := range parent {
		if p == StateDir {
			at = i
		}
	}
	for _, d := range parent[at:] {
		if err := plainName(d); err != nil {
			return "", nil, "", fmt.Errorf("%s: %w", path, ErrNotStateFile)
		}
	}
	base = strings.Join(parent[:at], sep)
	switch {
	case base == "" && strings.HasPrefix(path, sep):
		base = sep
	case base == "":
		base = "."
	}
	if at == len(parent) {
		return base, nil, name, nil
	}
	return base, parent[at:], name, nil
}

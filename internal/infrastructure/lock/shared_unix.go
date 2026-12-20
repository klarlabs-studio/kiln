//go:build unix

package lock

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// A slot directory several box users share (ADR 0017, change 2) is
// group-writable, so any of them can plant a symlink or a hard link under
// any name in it, aimed at a file another box user or the operator can
// write (review of #284). Every name kiln opens there, and in a box's own
// directory alike, goes through openEntry: no link is followed, and only a
// regular file with one link is used. It is written, truncated, dated or
// given a mode only through that descriptor, and only when this uid or root
// owns it.

// ErrUnsafeEntry is a name in the slot directory that is not a regular file
// of its own: a link, a directory, a device or a FIFO.
var ErrUnsafeEntry = errors.New("not a regular file with one link")

// sharedDir reports whether dir is a slot directory several box users share:
// group-writable, the _kiln group's, made 3770 by the box user's install
// script. A box's own slot directory is 0750.
func sharedDir(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm()&0o020 != 0
}

// checkShared refuses a shared slot directory one box could use against
// another: a symlink, or one that is not sticky, where any member could
// unlink or rename another's entries and plant its own in their place.
func checkShared(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symlink: kiln takes no slots through one", dir)
	case !info.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case info.Mode().Perm()&0o020 != 0 && info.Mode()&fs.ModeSticky == 0:
		return fmt.Errorf("%s is group-writable and not sticky, so one box could replace another's "+
			"slots: make it 3770 (kiln box install --user does)", dir)
	}
	return nil
}

// fileMode is the mode a file kiln makes in dir is created with: the group's
// in a shared directory, so every box user can open and lock it.
func fileMode(dir string) fs.FileMode {
	if sharedDir(dir) {
		return 0o660
	}
	return 0o600
}

// entry is a name in the slot directory, opened by openEntry.
type slotEntry struct {
	*os.File
	// mine: this uid or root owns it, and kiln may write, truncate, date
	// and chmod it through the descriptor.
	mine bool
}

// openEntry opens path without following a link (O_NOFOLLOW), without
// blocking on a FIFO (O_NONBLOCK), and keeps it only when it is a regular
// file with one link.
func openEntry(path string, flag int, perm fs.FileMode) (*slotEntry, error) {
	f, err := os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, perm) //nolint:gosec // a name kiln makes in its own slot directory, opened without following links
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
			return nil, fmt.Errorf("%s: %w", path, ErrUnsafeEntry)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Nlink != 1 {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", path, ErrUnsafeEntry)
	}
	uid := uint32(myUID()) //nolint:gosec // a uid fits
	e := &slotEntry{File: f, mine: st.Uid == uid || st.Uid == 0}
	if st.Uid == uid && sharedDir(filepath.Dir(path)) {
		// The group's, whatever the umask: through the descriptor only.
		_ = f.Chmod(0o660)
	}
	return e, nil
}

// replace writes data as the entry's whole content, through its descriptor.
func (e *slotEntry) replace(data []byte) error {
	if !e.mine {
		return fmt.Errorf("%s belongs to another box user: kiln writes only its own", e.Name())
	}
	if err := e.Truncate(0); err != nil {
		return err
	}
	_, err := e.WriteAt(data, 0)
	return err
}

// touch dates the entry now, through its descriptor.
func (e *slotEntry) touch(now time.Time) error {
	if !e.mine {
		return nil
	}
	tv := []syscall.Timeval{syscall.NsecToTimeval(now.UnixNano()), syscall.NsecToTimeval(now.UnixNano())}
	return syscall.Futimes(int(e.Fd()), tv)
}

// readEntry is the content of the name at path, read without following a
// link; nothing for anything that is not a regular file of its own.
func readEntry(path string) ([]byte, error) {
	e, err := openEntry(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = e.Close() }()
	return io.ReadAll(io.LimitReader(e, 1<<16))
}

// writeEntry makes or rewrites the name at path with data, without
// following a link, and only when it is this uid's or root's.
func writeEntry(path string, data []byte) error {
	e, err := openEntry(path, os.O_RDWR|os.O_CREATE, fileMode(filepath.Dir(path)))
	if err != nil {
		return err
	}
	defer func() { _ = e.Close() }()
	return e.replace(data)
}

// queueDir makes the queue's directory, or checks the one there: a real
// directory, not a link. Beside shared slots it must also be sticky and
// root's (the install script makes it) or this uid's: a directory another
// box user owns, that user could rename away and replace with a link.
func queueDir(dir string) error {
	parent := filepath.Dir(dir)
	if !sharedDir(parent) {
		return os.MkdirAll(dir, 0o750)
	}
	if err := checkShared(parent); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o770); err == nil {
		pinfo, perr := os.Lstat(parent)
		if perr != nil {
			return perr
		}
		if err := os.Chmod(dir, pinfo.Mode()&(fs.ModePerm|fs.ModeSetgid|fs.ModeSticky)); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	uid := uint32(myUID()) //nolint:gosec // a uid fits
	switch {
	case info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() || !ok:
		return fmt.Errorf("%s is not a directory of its own", dir)
	case st.Uid != 0 && st.Uid != uid:
		return fmt.Errorf("%s belongs to uid %d, which could replace it: kiln box install --user makes it root's", dir, st.Uid)
	case info.Mode()&fs.ModeSticky == 0:
		return fmt.Errorf("%s is not sticky: make it 3770 (kiln box install --user does)", dir)
	}
	return nil
}

// myUID is this process's uid; a test stands in another box user.
var myUID = os.Getuid

// sharedHolder is what a holder record says in a shared directory: who, by
// uid, and nothing of the repository, its path or its pull requests, which
// every member of the group can read (review of #284).
func sharedHolder() string {
	return fmt.Sprintf("a box of uid %d", myUID())
}

// saltFile is the per-machine secret in a shared slot directory that salts
// the hashes in the line's place names (#288): root's, readable by the
// _kiln group only, made by the install script. Without it anyone who can
// list the line could confirm a repository name they guess from its hash.
const saltFile = ".salt"

// saltOwner is the uid whose salt kiln trusts: root's. A box user could
// make the file before the install script does, and would know the salt.
var saltOwner = 0

// sharedSalt reads the salt of the shared slot directory slots, refusing
// one it cannot trust: missing, not root's, a link or not a regular file
// with one link, readable by others than root and the group, or short.
func sharedSalt(slots string) ([]byte, error) {
	path := filepath.Join(slots, saltFile)
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0) //nolint:gosec // the salt's fixed name in the slot directory, opened without following links
	if err != nil {
		return nil, fmt.Errorf("the shared slots' salt %s: %w (kiln box install --user makes it)", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !ok || !info.Mode().IsRegular() || st.Nlink != 1:
		return nil, fmt.Errorf("the shared slots' salt %s: %w", path, ErrUnsafeEntry)
	case int(st.Uid) != saltOwner:
		return nil, fmt.Errorf("the shared slots' salt %s belongs to uid %d, not root: a box could know it — "+
			"kiln box install --user makes it afresh", path, st.Uid)
	case info.Mode().Perm()&0o007 != 0:
		return nil, fmt.Errorf("the shared slots' salt %s can be read by every user (mode %o)", path, info.Mode().Perm())
	}
	salt, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return nil, err
	}
	if len(salt) < 16 {
		return nil, fmt.Errorf("the shared slots' salt %s is too short (%d bytes)", path, len(salt))
	}
	return salt, nil
}

package lock

import (
	"io/fs"
	"os"
	"path/filepath"
)

// sharedDir reports whether dir is a slot directory several box users share
// (ADR 0017, change 2): group-writable, the _kiln group's, made 2770 by the
// box user's install script. A box's own slot directory is 0750.
func sharedDir(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm()&0o020 != 0
}

// fileMode is the mode a file kiln makes in dir is created with: the
// group's in a shared directory, so every box user can open and lock it.
func fileMode(dir string) fs.FileMode {
	if sharedDir(dir) {
		return 0o660
	}
	return 0o600
}

// settle gives a file kiln just made in dir its mode, which the umask may
// have cut: in a shared directory, group read and write. Best-effort: a
// file another box user made is theirs to have settled.
func settle(f *os.File, dir string) {
	if sharedDir(dir) {
		_ = f.Chmod(0o660)
	}
}

// settlePath is settle for a file named by path.
func settlePath(path string) {
	if sharedDir(filepath.Dir(path)) {
		_ = os.Chmod(path, 0o660)
	}
}

// mkdirShared makes dir as MkdirAll does, and gives a directory made under
// a shared one that one's mode (group write, and setgid where it is set),
// so the line beside shared slots is the group's too.
func mkdirShared(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	parent, err := os.Stat(filepath.Dir(dir))
	if err != nil || !sharedDir(filepath.Dir(dir)) {
		return nil //nolint:nilerr // a parent we cannot read is not shared
	}
	return os.Chmod(dir, parent.Mode()&(fs.ModePerm|fs.ModeSetgid))
}

// writeShared is os.WriteFile with the mode of the directory it writes in.
func writeShared(path string, data []byte) error {
	if err := os.WriteFile(path, data, fileMode(filepath.Dir(path))); err != nil {
		return err
	}
	settlePath(path)
	return nil
}

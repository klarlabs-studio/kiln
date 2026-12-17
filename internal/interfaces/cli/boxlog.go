package cli

import (
	"fmt"
	"os"
	"syscall"
)

// A box that runs as its own user (ADR 0015) has no StandardOutPath: launchd
// and systemd may open that file as root, and it sits in the box user's
// checkout, where a fork's run can replace .kiln/box.log with a symlink to
// /etc/sudoers (review of #229). Instead the unit names the log in
// KILN_BOX_LOG and kiln opens it itself, as the box user, refusing a
// symlink, then points its stdout and stderr, and every child's, at it.

// openBoxLog opens the box log for appending: created 0640 if missing,
// never through a symlink, and only a regular file.
func openBoxLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o640) //nolint:gosec // the box's own log, named by its unit
	if err != nil {
		return nil, fmt.Errorf("open the box log %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("the box log %s is not a regular file", path)
	}
	return f, nil
}

// redirectToBoxLog makes path this process's stdout and stderr.
func redirectToBoxLog(path string) error {
	f, err := openBoxLog(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	for _, fd := range []int{1, 2} {
		if err := dup2(int(f.Fd()), fd); err != nil {
			return fmt.Errorf("point fd %d at the box log: %w", fd, err)
		}
	}
	return nil
}

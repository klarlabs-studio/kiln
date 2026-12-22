// Package testpath gives a test binary a PATH that the tools of the user
// running it cannot change while it runs (#325).
//
// kiln's tool guard refuses a trusted run when a binary on PATH, in a
// directory the user can write, changed since its last record. Tests that
// boot kiln with the PATH of the user running the suite therefore failed
// whenever one of that user's tools updated mid-run (a self-updating CLI in
// ~/.local/bin, a Homebrew upgrade), for reasons that had nothing to do
// with the change under test.
package testpath

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// systemDirs are root's directories, which no tool update of the user
// running the suite reaches.
var systemDirs = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}

// Tools are what a suite runs from PATH: Required ones it cannot do
// without, and Optional ones whose tests skip on a machine that lacks them
// (and must still run on one that has them).
type Tools struct {
	Required []string
	Optional []string
}

// Fixed makes dir/bin hold a link to each named tool, as the current PATH
// resolves it now (links followed), and returns a PATH of dir/bin followed
// by the system directories. A required tool the machine lacks is an
// error; an optional one is left out. Tests that plant tools of their own
// keep prepending their own directories to it.
func Fixed(dir string, tools Tools) (string, error) {
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return "", err
	}
	for _, tool := range tools.Required {
		if err := link(bin, tool); err != nil {
			return "", err
		}
	}
	for _, tool := range tools.Optional {
		if err := link(bin, tool); err != nil && !errors.Is(err, exec.ErrNotFound) {
			return "", err
		}
	}
	entries := []string{bin}
	for _, d := range systemDirs {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			entries = append(entries, d)
		}
	}
	return strings.Join(entries, string(os.PathListSeparator)), nil
}

// link puts a link to tool, as PATH resolves it now, into bin.
func link(bin, tool string) error {
	found, err := exec.LookPath(tool)
	if err != nil {
		return fmt.Errorf("testpath: the suite needs %s: %w", tool, err)
	}
	target, err := filepath.EvalSymlinks(found)
	if err != nil {
		return fmt.Errorf("testpath: %s: %w", tool, err)
	}
	if err := os.Symlink(target, filepath.Join(bin, tool)); err != nil {
		return fmt.Errorf("testpath: %s: %w", tool, err)
	}
	return nil
}

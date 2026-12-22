package testpath

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The fixed PATH holds the tool directory and system directories only:
// nothing from the PATH of the user running the suite, whose tools may be
// updated while it runs (#325).
func TestFixedHoldsTheToolDirectoryAndSystemDirectoriesOnly(t *testing.T) {
	operator := t.TempDir()
	tool := filepath.Join(operator, "mytool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho mine\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	t.Setenv("PATH", operator+string(os.PathListSeparator)+os.Getenv("PATH"))

	dir := t.TempDir()
	path, err := Fixed(dir, Tools{Required: []string{"mytool", "sh"}, Optional: []string{"kiln-no-such-tool-325"}})
	if err != nil {
		t.Fatal(err)
	}
	entries := filepath.SplitList(path)
	if entries[0] != filepath.Join(dir, "bin") {
		t.Errorf("first entry %q, want the tool directory", entries[0])
	}
	for _, e := range entries[1:] {
		if !isSystem(e) {
			t.Errorf("PATH holds %q, not a system directory", e)
		}
		if e == operator {
			t.Errorf("PATH holds the operator's directory %q", e)
		}
	}
	// The tool resolves through the fixed directory, to the file it
	// resolved to when the directory was made.
	t.Setenv("PATH", path)
	got, err := exec.LookPath("mytool")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, filepath.Join(dir, "bin")) {
		t.Errorf("mytool resolves to %q, want the fixed directory", got)
	}
	target, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(tool)
	if target != want {
		t.Errorf("mytool links to %q, want %q", target, want)
	}
}

// A tool the suite names but the machine lacks is an error, not a test
// that fails later for a reason nobody can see.
func TestFixedRefusesAMissingTool(t *testing.T) {
	if _, err := Fixed(t.TempDir(), Tools{Required: []string{"kiln-no-such-tool-325"}}); err == nil || !strings.Contains(err.Error(), "kiln-no-such-tool-325") {
		t.Errorf("Fixed = %v, want an error naming the missing tool", err)
	}
}

// An optional tool the machine has is linked, so its tests run; one it
// lacks is left out, and its tests skip as they would anywhere.
func TestFixedLinksAnOptionalToolThatExists(t *testing.T) {
	dir := t.TempDir()
	path, err := Fixed(dir, Tools{Optional: []string{"sh", "kiln-no-such-tool-325"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", path)
	if got, err := exec.LookPath("sh"); err != nil || !strings.HasPrefix(got, filepath.Join(dir, "bin")) {
		t.Errorf("sh resolves to %q (%v), want the fixed directory", got, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "bin", "kiln-no-such-tool-325")); !os.IsNotExist(err) {
		t.Errorf("a missing optional tool was linked: %v", err)
	}
}

// The system directories are root's, so no tool update of the user running
// the suite reaches them.
func isSystem(dir string) bool {
	for _, s := range systemDirs {
		if dir == s {
			return true
		}
	}
	return false
}

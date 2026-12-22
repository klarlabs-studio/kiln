//go:build unix

package task_test

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/task"
)

// keepWithin runs Keep and fails the test, rather than hanging it, when a
// match blocks the copy.
func keepWithin(t *testing.T, tree, dest string, globs []string) ([]ports.KeptFile, error) {
	t.Helper()
	type result struct {
		kept []ports.KeptFile
		err  error
	}
	done := make(chan result, 1)
	go func() {
		kept, err := task.Keep(tree, dest, globs)
		done <- result{kept, err}
	}()
	select {
	case r := <-done:
		return r.kept, r.err
	case <-time.After(5 * time.Second):
		t.Fatal("Keep blocked on a match: a special file in the worktree stalls the run")
		return nil, nil
	}
}

func TestAFIFOInTheWorktreeIsRefusedWithoutBlocking(t *testing.T) {
	tree, dest := t.TempDir(), t.TempDir()
	write(t, filepath.Join(tree, "reports", "a.sarif"), "{}\n")
	// A build can leave a named pipe where a report is expected. Nobody ever
	// writes to it, so opening it for reading would wait forever.
	if err := syscall.Mkfifo(filepath.Join(tree, "reports", "b.sarif"), 0o600); err != nil {
		t.Fatal(err)
	}

	kept, err := keepWithin(t, tree, dest, []string{"reports/*.sarif"})
	if err == nil || !strings.Contains(err.Error(), "b.sarif is not a regular file") {
		t.Errorf("err = %v, want it to name the pipe as not a regular file", err)
	}
	if len(kept) != 1 || kept[0].Name != filepath.Join("reports", "a.sarif") {
		t.Errorf("kept = %+v, want the regular report kept beside the refused pipe", kept)
	}
	if _, err := os.Lstat(filepath.Join(dest, "reports", "b.sarif")); err == nil {
		t.Error("the pipe left a file in the keep directory")
	}
}

func TestAHardLinkedOutputIsKept(t *testing.T) {
	tree, dest := t.TempDir(), t.TempDir()
	// cargo uplifts target/release/<bin> as a hard link to its copy under
	// deps/ (measured on Linux: two links), so a keep: on a built binary
	// names a file with more than one link. Refusing it would break that.
	write(t, filepath.Join(tree, "target", "release", "deps", "app-0123"), "binary\n")
	if err := os.Link(filepath.Join(tree, "target", "release", "deps", "app-0123"), filepath.Join(tree, "target", "release", "app")); err != nil {
		t.Fatal(err)
	}

	kept, err := keepWithin(t, tree, dest, []string{"target/release/app"})
	if err != nil || len(kept) != 1 {
		t.Fatalf("kept = %+v, err = %v; want the hard-linked binary kept", kept, err)
	}
	body, err := os.ReadFile(filepath.Join(dest, "target", "release", "app"))
	if err != nil || string(body) != "binary\n" {
		t.Errorf("kept content = %q, %v", body, err)
	}
}

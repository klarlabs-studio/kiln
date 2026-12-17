package execx

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
)

// A pipe handed as ExtraFiles[0] is the child's fd 3, and only that child's:
// this is how cosign gets a signing key without an environment variable or a
// file (ADR 0012).
func TestExtraFilesReachTheChildAsFd3(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("through the pipe"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	defer func() { _ = r.Close() }()

	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", "cat /dev/fd/3"}, ExtraFiles: []*os.File{r},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Stdout != "through the pipe" {
		t.Fatalf("child read %q from fd 3", res.Stdout)
	}
}

func TestWithoutExtraFilesFd3IsClosed(t *testing.T) {
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", "if [ -e /dev/fd/3 ] && cat /dev/fd/3 >/dev/null 2>&1; then echo open; else echo closed; fi"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != "closed" {
		t.Fatalf("fd 3 is %s in a child that was given nothing", res.Stdout)
	}
}

// SensitiveStdout is for a command that prints a secret: the output goes to
// the caller's writer and nowhere else. Not into Result, which callers log, and
// not into an ExitError, which reaches the ledger.
func TestSensitiveStdoutStaysOutOfResultAndErrors(t *testing.T) {
	var got bytes.Buffer
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", "printf AGE-SECRET-KEY-TEST"},
		Stdout: &got, SensitiveStdout: true,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got.String() != "AGE-SECRET-KEY-TEST" {
		t.Fatalf("caller's writer got %q", got.String())
	}
	if res.Stdout != "" {
		t.Fatalf("Result.Stdout = %q, want nothing", res.Stdout)
	}

	got.Reset()
	_, err = NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", "printf '%s-%s' AGE SECRETKEY; echo failed >&2; exit 2"},
		Stdout: &got, SensitiveStdout: true,
	})
	var ee *ExitError
	if !asExit(err, &ee) {
		t.Fatalf("err = %v, want an ExitError", err)
	}
	// Assembled by the child, so the argv in the error can't contain it.
	if strings.Contains(ee.Combined, "AGE-SECRETKEY") || strings.Contains(ee.Error(), "AGE-SECRETKEY") {
		t.Fatalf("the secret reached the error: %+v", ee)
	}
	if !strings.Contains(ee.Error(), "failed") {
		t.Errorf("stderr should still be reported: %v", ee)
	}
}

func TestSensitiveStdoutNeedsAWriter(t *testing.T) {
	if _, err := NewSystem().Run(t.Context(), Cmd{Name: "true", SensitiveStdout: true}); err == nil {
		t.Fatal("ran a sensitive command with nowhere to put its output")
	}
}

func TestExtraFilesAreRefusedUnderConfinement(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	_, err = NewSystem().Run(t.Context(), Cmd{
		Name: "true", ExtraFiles: []*os.File{r}, Confine: &Confinement{Root: t.TempDir()},
	})
	if err == nil {
		t.Fatal("handed a file to a confined command: an untrusted run never gets one")
	}
}

func TestFakeWritesSensitiveStdoutToTheWriterOnly(t *testing.T) {
	f := NewFake().On("security", Response{Stdout: "AGE-SECRET-KEY-TEST"})
	var got bytes.Buffer
	res, err := f.Run(t.Context(), Cmd{Name: "security", Stdout: &got, SensitiveStdout: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != "AGE-SECRET-KEY-TEST" || res.Stdout != "" {
		t.Fatalf("writer = %q, Result.Stdout = %q", got.String(), res.Stdout)
	}
}

func asExit(err error, target **ExitError) bool { return errors.As(err, target) }

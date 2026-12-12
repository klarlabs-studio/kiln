package execx

import (
	"os"
	"path/filepath"
	"testing"
)

func script(t *testing.T, dir, name, out string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf "+out+"\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	return path
}

// #167: a binary that appears on PATH after boot, ahead of the one kiln
// resolved, is not what kiln runs. The resolution happens once, before any
// run; what a run plants later is the tool guard's to catch.
func TestResolvedBinariesIgnoreALaterShadowOnPATH(t *testing.T) {
	real, early := t.TempDir(), t.TempDir()
	want := script(t, real, "kiln-tool", "real")
	t.Setenv("PATH", early+string(os.PathListSeparator)+real+string(os.PathListSeparator)+os.Getenv("PATH"))

	s := Resolve("kiln-tool", "kiln-no-such-binary-xyz")
	script(t, early, "kiln-tool", "planted")

	if got, err := s.LookPath("kiln-tool"); err != nil || got != want {
		t.Errorf("LookPath = %q, %v, want %s", got, err, want)
	}
	res, err := s.Run(t.Context(), Cmd{Name: "kiln-tool"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Stdout != "real" {
		t.Errorf("ran %q, want the binary resolved at boot", res.Stdout)
	}
	if got := s.Resolved(); len(got) != 1 || got[0] != want {
		t.Errorf("Resolved = %q, want [%s]", got, want)
	}
	// A name kiln did not resolve up front is still looked up.
	if res, err := s.Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", "printf ok"}}); err != nil || res.Stdout != "ok" {
		t.Errorf("unpinned sh = %q, %v", res.Stdout, err)
	}
}

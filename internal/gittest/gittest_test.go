package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A test repository starts no background git: git commit and fetch spawn a
// detached `git maintenance run --auto` by default, which goes on writing
// into .git after the test, so the test's TempDir cleanup fails with
// "directory not empty". The setting is the repository's own, so git run by
// the code under test, with the developer's or the CI's config, is covered
// too.
func TestARepositoryStartsNoBackgroundMaintenance(t *testing.T) {
	trace := filepath.Join(t.TempDir(), "trace.json")
	t.Setenv("GIT_TRACE2_EVENT", trace)

	r := New(t)
	r.Commit("first", "a.txt", "one\n")
	c := r.Clone(t)
	r.Commit("second", "a.txt", "two\n")
	c.Git("fetch", "-q", "origin")
	c.Commit("third", "b.txt", "three\n")
	// git as the code under test runs it: the caller's own config.
	cmd := exec.Command("git", "-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "--allow-empty", "-m", "fourth")
	cmd.Dir = r.Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	got, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(got), "\n") {
		if strings.Contains(line, `"maintenance"`) || strings.Contains(line, `"gc","--auto"`) {
			t.Fatalf("background git started: %s", line)
		}
	}
}

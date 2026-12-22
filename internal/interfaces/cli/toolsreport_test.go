package cli

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The read-only recovery report (#179): after a refusal, the operator sees
// which record refuses which path, which run took it and how far it was
// observed, without acknowledging anything. Trusted runs still refuse after
// it, and the refusal names it.
func TestToolsReportShowsTheEvidenceAndChangesNothing(t *testing.T) {
	repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
prove: {from: warden}
`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	state := t.TempDir()
	t.Setenv("KILN_TOOLGUARD_DIR", state)
	userBin := filepath.Join(t.TempDir(), "brew-bin")
	if err := os.MkdirAll(userBin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", userBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "pull_request", "--fork", "--quiet"); code != ExitOK {
		t.Fatalf("fork run: exit %d: %s", code, errOut)
	}
	installed := filepath.Join(userBin, "tsql")
	if err := os.WriteFile(installed, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	_, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet")
	if code == ExitOK || !strings.Contains(errOut, "kiln box tools-report") {
		t.Fatalf("push run: exit %d, want a refusal naming kiln box tools-report: %s", code, errOut)
	}

	before := snapshotDir(t, state)
	out, errOut, code := capture(t, "box", "tools-report", "--all")
	if code != ExitOK {
		t.Fatalf("tools-report: exit %d: %s", code, errOut)
	}
	for _, want := range []string{installed, "new since the record", "observed to the run's end", "run "} {
		if !strings.Contains(out, want) {
			t.Errorf("the report does not say %q:\n%s", want, out)
		}
	}
	jsonOut, _, code := capture(t, "box", "tools-report", "--all", "--json")
	var parsed []map[string]any
	if code != ExitOK || json.Unmarshal([]byte(jsonOut), &parsed) != nil || len(parsed) != 1 {
		t.Errorf("tools-report --json: exit %d, %q", code, jsonOut)
	}
	if after := snapshotDir(t, state); after != before {
		t.Fatalf("the report changed the tool guard's state:\nbefore %s\nafter  %s", before, after)
	}
	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet"); code == ExitOK {
		t.Fatalf("a trusted run started after the report: it acknowledged something: %s", errOut)
	}
}

// snapshotDir is every file under dir with its bytes, as one string: the
// archive of acknowledged records included.
func snapshotDir(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path) //nolint:gosec // test state
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		b.WriteString(rel + "=" + string(raw) + ";")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

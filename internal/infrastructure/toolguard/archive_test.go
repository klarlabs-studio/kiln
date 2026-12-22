package toolguard

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

func archived(t *testing.T, g *Guard) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(g.StateDir, "acknowledged", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// #314: an acknowledgement keeps the record it replaces, unchanged, beside
// the records: the run that took it, how it ended, and what it fingerprinted
// are still there after the operator accepted the change.
func TestAckArchivesTheRecordItReplaces(t *testing.T) {
	bin, g := box(t)
	repo := t.TempDir()
	w, err := g.Watch(t.Context(), repo, "run-7", true)
	if err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(bin, "go"), "go install")
	if _, err := w.Finish(t.Context(), ports.OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	path, err := g.recordPath(repo, true)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := g.Ack(t.Context(), repo); err != nil {
		t.Fatal(err)
	}

	files := archived(t, g)
	if len(files) != 1 {
		t.Fatalf("archive = %q, want the replaced record", files)
	}
	kept, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(kept, before) {
		t.Errorf("archived record differs from the one replaced:\n%s\nwant\n%s", kept, before)
	}
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	if !strings.HasPrefix(filepath.Base(files[0]), name+"-") {
		t.Errorf("archive name %s does not name record %s", filepath.Base(files[0]), name)
	}
	if info, err := os.Stat(files[0]); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("archive mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(filepath.Dir(files[0])); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("archive directory mode = %v, %v; want 0700", info.Mode().Perm(), err)
	}

	// Evidence only: the archived record shows the change, and nothing that
	// decides a refusal reads it.
	if err := g.Verify(t.Context()); err != nil {
		t.Errorf("Verify read the archive: %v", err)
	}
	if reports, err := g.Report(t.Context(), ""); err != nil || len(reports) != 1 {
		t.Errorf("Report = %d records, %v; want only the live baseline", len(reports), err)
	}
}

// A record the acknowledgement removes (a same-repo run's) is kept too.
func TestAckArchivesARemovedRecord(t *testing.T) {
	bin, g := box(t)
	watchRun(t, g, t.TempDir(), false, func() { exe(t, filepath.Join(bin, "cosign"), "planted") })
	if _, err := g.Ack(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if records, _ := filepath.Glob(filepath.Join(g.StateDir, "*.json")); len(records) != 0 {
		t.Errorf("records = %q, want the same-repo record removed", records)
	}
	if files := archived(t, g); len(files) != 1 || !strings.Contains(filepath.Base(files[0]), "-run-") {
		t.Errorf("archive = %q, want the removed run record", files)
	}
}

// Fail closed: when the record cannot be kept, the acknowledgement replaces
// nothing, and the refusal stands.
func TestAckReplacesNothingWhenTheArchiveFails(t *testing.T) {
	bin, g := box(t)
	repo := t.TempDir()
	watchRun(t, g, repo, true, func() { exe(t, filepath.Join(bin, "go"), "go install") })
	path, err := g.recordPath(repo, true)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A file where the archive directory goes.
	if err := os.WriteFile(filepath.Join(g.StateDir, "acknowledged"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := g.Ack(t.Context(), repo); err == nil {
		t.Fatal("Ack succeeded without keeping the record")
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, before) {
		t.Error("the record was replaced though it was not kept")
	}
	refuses(t, g, filepath.Join(bin, "go"))
}

// Bounded: each record keeps its newest archiveKeep copies; another
// record's, even one whose name starts the same, are its own.
func TestTheArchiveKeepsTheNewestCopiesOfEachRecord(t *testing.T) {
	bin, g := box(t)
	repo := t.TempDir()
	watchRun(t, g, repo, true, func() { exe(t, filepath.Join(bin, "go"), "go install") })
	path, err := g.recordPath(repo, true)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	dir := filepath.Join(g.StateDir, "acknowledged")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range archiveKeep + 5 {
		stamp := old.Add(time.Duration(i) * time.Hour).Format(archiveStamp)
		for _, n := range []string{name, name + "-run"} {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%s.json", n, stamp)), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	if _, err := g.Ack(t.Context(), repo); err != nil {
		t.Fatal(err)
	}

	var mine, sibling []string
	for _, f := range archived(t, g) {
		base := filepath.Base(f)
		if strings.HasPrefix(base, name+"-run-") {
			sibling = append(sibling, base)
		} else {
			mine = append(mine, base)
		}
	}
	if len(mine) != archiveKeep {
		t.Errorf("%d copies of the record kept, want %d", len(mine), archiveKeep)
	}
	oldest := fmt.Sprintf("%s-%s.json", name, old.Format(archiveStamp))
	for _, m := range mine {
		if m == oldest {
			t.Errorf("the oldest copy %s was kept over the new one", m)
		}
	}
	if len(sibling) != archiveKeep+5 {
		t.Errorf("%d copies of the sibling record left, want all %d", len(sibling), archiveKeep+5)
	}
}

// The archive is listed, read only: which record, when it was replaced,
// which run took it and how that run ended.
func TestAcknowledgedListsTheArchive(t *testing.T) {
	bin, g := box(t)
	repo := t.TempDir()
	w, err := g.Watch(t.Context(), repo, "run-7", true)
	if err != nil {
		t.Fatal(err)
	}
	exe(t, filepath.Join(bin, "go"), "go install")
	if _, err := w.Finish(t.Context(), ports.OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Second)
	if _, err := g.Ack(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	junk := filepath.Join(g.StateDir, "acknowledged", "junk.json")
	garbled := filepath.Join(g.StateDir, "acknowledged", "rec-"+time.Now().UTC().Format(archiveStamp)+".json")
	for _, f := range []string{junk, garbled} {
		if err := os.WriteFile(f, []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	list, err := g.Acknowledged()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("Acknowledged = %+v, want the record and the two unreadable files", list)
	}
	a := list[0]
	if a.Repo != repo || a.RunID != "run-7" || string(a.Outcome) != "failed" || a.Replaced.Before(start) || a.Problem != "" {
		t.Errorf("archived = %+v", a)
	}
	problems := map[string]string{}
	for _, a := range list[1:] {
		problems[a.File] = a.Problem
	}
	if problems[junk] != "not named <record>-<time>.json" || !strings.HasPrefix(problems[garbled], "not a record: ") {
		t.Errorf("unreadable files = %q, want each listed with its problem", problems)
	}
}

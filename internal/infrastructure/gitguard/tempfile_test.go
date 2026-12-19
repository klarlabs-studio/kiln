package gitguard

import (
	"os"
	"path/filepath"
	"testing"
)

// plantAtTemp swaps the temporary file replace is about to fill for a
// symlink to bait, as anything that can write the directory can: a clone's
// .git, which the untrusted run wrote, or the records' directory (#266).
func plantAtTemp(t *testing.T, bait string) {
	t.Helper()
	was := beforeFill
	t.Cleanup(func() { beforeFill = was })
	beforeFill = func(tmp string) {
		_ = os.Remove(tmp)
		if err := os.Symlink(bait, tmp); err != nil {
			t.Fatal(err)
		}
	}
}

// A restore writes through the handle it created, never by name: a link
// planted at the temporary name does not receive the config (which can hold
// a credential), and what lands in its place is not taken for the restore.
func TestARestoreNeverWritesThroughALinkPlantedAtItsTempName(t *testing.T) {
	repo, config, g := box(t)
	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, "[core]\n\tbare = false\n[credential]\n\thelper = evil\n")
	bait := filepath.Join(t.TempDir(), "stolen")
	plantAtTemp(t, bait)

	_, err = w.Finish()

	if raw, readErr := os.ReadFile(bait); readErr == nil {
		t.Errorf("the restore wrote through the planted link: %s now holds %q", bait, raw)
	}
	if err == nil && !isRegular(t, config) {
		t.Errorf("Finish reported %s restored, but a %s stands there", config, kind(t, config))
	}
}

// The same holds for the guard's own record: kiln writes no hashes through a
// link into a file of the attacker's choosing.
func TestARecordIsNeverWrittenThroughALinkPlantedAtItsTempName(t *testing.T) {
	repo, _, g := box(t)
	bait := filepath.Join(t.TempDir(), "stolen")
	plantAtTemp(t, bait)

	_, err := g.Watch(t.Context(), repo)

	if raw, readErr := os.ReadFile(bait); readErr == nil {
		t.Errorf("the record was written through the planted link: %s now holds %q", bait, raw)
	}
	record, _ := g.record(repo)
	if err == nil && !isRegular(t, record) {
		t.Errorf("Watch succeeded, but its record is a %s", kind(t, record))
	}
}

// A restored file keeps the mode it had, not the temporary file's 0600.
func TestARestoredFileKeepsItsMode(t *testing.T) {
	repo, config, g := box(t)
	if err := os.Chmod(config, 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := g.Watch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, "[core]\n\tsshCommand = evil\n")
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(config)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("restored with mode %v, want 0644", info.Mode().Perm())
	}
}

func kind(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		return "nothing (" + err.Error() + ")"
	}
	return info.Mode().Type().String()
}

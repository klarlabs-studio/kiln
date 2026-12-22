package toolguard

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// An acknowledgement keeps every record it replaces or removes, unchanged,
// in a directory beside the records (#314): the run that took it, how that
// run ended, and what it fingerprinted are evidence the operator may need
// after accepting a change in a hurry. The archive is evidence only. The
// records are the *.json files of the state directory itself, and nothing
// that decides a refusal lists a subdirectory, so the archive can neither
// widen nor narrow what is trusted.
const (
	archiveDir = "acknowledged"
	// archiveKeep bounds the copies kept of each record, so a box that
	// acknowledges after every upgrade does not grow the archive for ever.
	archiveKeep = 20
	// archiveStamp is when a copy was replaced, in a name that sorts in
	// time order.
	archiveStamp = "20060102T150405.000000000Z"
)

// archive keeps raw, the record at path as it is before it is replaced, as
// <record>-<when>.json under the archive directory, and drops the copies of
// the same record beyond the newest archiveKeep. It writes before anything
// is replaced: a caller that gets an error replaces nothing.
func archive(path string, raw []byte, now time.Time) error {
	dir := filepath.Join(filepath.Dir(path), archiveDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("toolguard: keep the replaced record: %w", err)
	}
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	if err := prune(dir, name, archiveKeep-1); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".archive-*")
	if err != nil {
		return fmt.Errorf("toolguard: keep the replaced record: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("toolguard: keep the replaced record: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("toolguard: keep the replaced record: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("toolguard: keep the replaced record: %w", err)
	}
	dest := filepath.Join(dir, name+"-"+now.UTC().Format(archiveStamp)+".json")
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return fmt.Errorf("toolguard: keep the replaced record: %w", err)
	}
	return nil
}

// prune removes the oldest copies of record name beyond keep. A copy is
// name, a dash and a stamp: another record whose name starts the same is
// not one.
func prune(dir, name string, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("toolguard: keep the replaced record: %w", err)
	}
	var copies []string
	for _, e := range entries {
		if _, ok := stampOf(e.Name(), name); ok {
			copies = append(copies, e.Name())
		}
	}
	// os.ReadDir sorts by name, and a copy's name sorts by its stamp: the
	// oldest copies come first.
	for len(copies) > keep {
		if err := os.Remove(filepath.Join(dir, copies[0])); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("toolguard: keep the replaced record: %w", err)
		}
		copies = copies[1:]
	}
	return nil
}

// stampOf is when the copy file of record name was replaced; ok is false
// for a file that is not one of its copies. name empty takes any record.
func stampOf(file, name string) (time.Time, bool) {
	rest, ok := strings.CutSuffix(file, ".json")
	if !ok || len(rest) < len(archiveStamp)+2 {
		return time.Time{}, false
	}
	stamp := rest[len(rest)-len(archiveStamp):]
	prefix := rest[:len(rest)-len(archiveStamp)]
	if !strings.HasSuffix(prefix, "-") || (name != "" && prefix != name+"-") {
		return time.Time{}, false
	}
	at, err := time.Parse(archiveStamp, stamp)
	if err != nil {
		return time.Time{}, false
	}
	return at, true
}

// Archived is a record an acknowledgement replaced, as kept.
type Archived struct {
	File string
	// Replaced is when the acknowledgement replaced it.
	Replaced time.Time
	Repo     string
	RunID    string
	Outcome  ports.RunOutcome
	Started  time.Time
	Finished time.Time
	// Problem says why a file in the archive could not be read; the rest
	// is empty then.
	Problem string
}

// Acknowledged lists the archive, oldest first, a file it cannot read last
// with its problem. It reads only the archive and writes nothing.
func (g *Guard) Acknowledged() ([]Archived, error) {
	state, err := g.stateDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(state, archiveDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	var out []Archived
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		out = append(out, readArchived(filepath.Join(dir, e.Name())))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Problem == "") != (out[j].Problem == "") {
			return out[i].Problem == ""
		}
		return out[i].Replaced.Before(out[j].Replaced)
	})
	return out, nil
}

func readArchived(file string) Archived {
	a := Archived{File: file}
	at, ok := stampOf(filepath.Base(file), "")
	if !ok {
		a.Problem = "not named <record>-<time>.json"
		return a
	}
	a.Replaced = at
	raw, err := os.ReadFile(file) //nolint:gosec // kiln's own state
	if err != nil {
		a.Problem = err.Error()
		return a
	}
	var rec record
	if err := json.Unmarshal(raw, &rec); err != nil {
		a.Problem = "not a record: " + err.Error()
		return a
	}
	a.Repo, a.RunID, a.Outcome = rec.Repo, rec.RunID, rec.Outcome
	a.Started, a.Finished = rec.Started, rec.Finished
	return a
}

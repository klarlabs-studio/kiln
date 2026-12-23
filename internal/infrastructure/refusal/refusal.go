// Package refusal tells the forge, and the box's operator, that a box
// refuses to build (#351).
//
// A guard that refuses trusted runs until an operator has looked is right
// to refuse; what went wrong on 2026-12-22 is that nobody heard. Every box
// on a machine exited on every tick for two hours, and a pull request
// without a check looks like a slow queue. Here a refused commit gets kiln's
// prove check, failed, with the reason in general terms, and its warden
// status as pending where its own run would publish one, the repository's
// warden config (on the box's watched branch, never the commit's own) turns
// it on, and none is there yet; and the box keeps a record its operator's
// commands read.
//
// Everything goes through the forge's API: the tools on the machine may be
// what changed, so a refused box runs none of them.
//
// The record is kiln's, not the clone's: it lives beside the tool guard's
// records, under the user's cache, keyed by the box's directory, where no
// run writes. It is read as a regular file only, never through a link or
// from a pipe, and never past a size bound.
package refusal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// Dir is the records' directory under the tool guard's state directory. Not
// the state directory itself: the tool guard reads every *.json there as a
// record of its own.
const Dir = "refusals"

// maxTold bounds the commits a record remembers telling: enough for every
// head a box watches, never a file that grows for good.
const maxTold = 256

// maxRecord bounds what is read of a record.
const maxRecord = 64 << 10

// errNotARecord is a record path that holds something other than a regular
// file: a link, a pipe, a directory.
var errNotARecord = errors.New("not a regular file")

// Forge is what a refused box asks the forge: a commit's statuses and the
// watched branch's warden config, by API.
type Forge interface {
	// FileAt is the file at path in ref (a commit id or a branch); found
	// is false when it has none.
	FileAt(ctx context.Context, ref, path string) ([]byte, bool, error)
	CommitStatus(ctx context.Context, sha, statusContext string) (string, bool, error)
	CreateStatus(ctx context.Context, sha, state, statusContext, description string) error
}

// Record is what a box keeps about its refusal: which guard, since when,
// and the commits told, the check and the status apart. It holds no words:
// what is printed is the fixed text for its kind.
type Record struct {
	Kind    string    `json:"kind"`
	Since   time.Time `json:"since"`
	Checked []string  `json:"checked,omitempty"`
	Pending []string  `json:"pending,omitempty"`
}

// Notice is ports.Refusals on a forge. Checks or Forge may be nil, for a
// box without a token or repository: the refusal is then recorded, and no
// commit is recorded as told, so a box that gets a token tells them.
type Notice struct {
	Checks ports.Reporter
	Forge  Forge
	// Path is the record: PathFor the box's directory.
	Path string
	// StatusFrom is the trusted branch whose warden config, as it is now,
	// decides whether warden posts a status and under which context: the
	// box's watched branch. Never the refused commit's own config, which a
	// fork's pull request writes: it could name another required check's
	// context, or turn on a status the repository never did (as warden's
	// ADR 0015 §2.6 reads it for warden status publish). Empty posts no
	// warden status.
	StatusFrom string
	Now        func() time.Time
	// Log is told of a record that could not be read. Nil discards.
	Log ports.Logger
}

var _ ports.Refusals = (*Notice)(nil)

// PathFor is the record of the box at boxDir, under the tool guard's state
// directory stateDir (KILN_TOOLGUARD_DIR, or the user's cache when empty).
func PathFor(stateDir, boxDir string) (string, error) {
	if stateDir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("refusal: %w", err)
		}
		stateDir = filepath.Join(base, "kiln", "toolguard")
	}
	sum := sha256.Sum256([]byte(envconfig.CanonicalDir(boxDir)))
	return filepath.Join(stateDir, Dir, hex.EncodeToString(sum[:8])+".refusal"), nil
}

// The words a refused commit gets. The prove check's title and summary,
// and the warden status's description (at most 140 characters).
const (
	checkTitle        = "This box refuses to build"
	statusDescription = "kiln's box refuses to build this commit: see Kiln / Prove"
)

func checkSummary(r ports.Refusal) string {
	return fmt.Sprintf("kiln did not build this commit: %s. Trusted runs on this box wait until %s. "+
		"Nothing is acknowledged automatically. Once the box runs again it builds the commit "+
		"on its next retry (`kiln retry` asks for one at once), and that run's checks replace this one.", r.Reason, r.Clear)
}

// Note records that the box refuses, telling no commit: a box without a
// forge, or before it knows which commits it would build. A record of the
// same refusal keeps its start.
func (n *Notice) Note(r ports.Refusal) error {
	_, err := n.note(r)
	return err
}

// note is the record for r: the one on file when it is r's, a new one
// otherwise. A record that cannot be read counts as none, and is said: an
// unreadable file must never silence a refusal.
func (n *Notice) note(r ports.Refusal) (Record, error) {
	rec, ok, err := Read(n.Path)
	if err != nil {
		n.log().Warn("the box's refusal record could not be read; starting a new one", "err", err)
		ok = false
	}
	if ok && rec.Kind == r.Kind {
		return rec, nil
	}
	rec = Record{Kind: r.Kind, Since: n.now()}
	return rec, n.save(rec)
}

// Refused implements ports.Refusals. The check and the status are told
// apart and remembered apart: one the forge refuses is asked again on the
// next tick, the other not repeated.
func (n *Notice) Refused(ctx context.Context, c ports.RefusedCommit, r ports.Refusal) error {
	rec, err := n.note(r)
	errs := []error{err}
	if n.Checks != nil && !slices.Contains(rec.Checked, c.SHA) {
		if err := n.Checks.Complete(ctx, ports.NameProve, c.SHA, ports.ConclusionFailure, checkTitle, checkSummary(r)); err != nil {
			errs = append(errs, fmt.Errorf("refusal: tell %s: %w", c.SHA, err))
		} else {
			rec.Checked = told(rec.Checked, c.SHA)
			errs = append(errs, n.save(rec))
		}
	}
	if c.WardenStatus && n.Forge != nil && n.StatusFrom != "" && !slices.Contains(rec.Pending, c.SHA) {
		if err := n.wardenPending(ctx, c.SHA); err != nil {
			errs = append(errs, fmt.Errorf("refusal: warden status of %s: %w", c.SHA, err))
		} else {
			rec.Pending = told(rec.Pending, c.SHA)
			errs = append(errs, n.save(rec))
		}
	}
	return errors.Join(errs...)
}

// told is list with sha, bounded.
func told(list []string, sha string) []string {
	list = append(list, sha)
	if len(list) > maxTold {
		list = list[len(list)-maxTold:]
	}
	return list
}

// wardenPending posts warden's status as pending on sha, under the context
// the trusted branch's config names, only where that config turns the
// status on and nothing is posted under it on sha: warden's run replaces
// it, and a status warden never posts would wait for good. Between reading
// and posting someone may post: the forge offers no compare-and-set.
func (n *Notice) wardenPending(ctx context.Context, sha string) error {
	statusContext, on, err := n.wardenStatus(ctx, n.StatusFrom)
	if err != nil || !on {
		return err
	}
	_, found, err := n.Forge.CommitStatus(ctx, sha, statusContext)
	if err != nil || found {
		return err
	}
	return n.Forge.CreateStatus(ctx, sha, "pending", statusContext, statusDescription)
}

func (n *Notice) wardenStatus(ctx context.Context, ref string) (string, bool, error) {
	for _, name := range provenance.WardenConfigNames {
		body, found, err := n.Forge.FileAt(ctx, ref, name)
		if err != nil {
			return "", false, err
		}
		if found {
			return provenance.WardenStatusOf(body)
		}
	}
	return "", false, nil
}

// EndIf ends the record at path when it is a refusal of kind: a check that
// covers only that guard passed, which says nothing of the others. A record
// that cannot be read is left, and its error returned.
func EndIf(path, kind string) error {
	rec, ok, err := Read(path)
	if err != nil || !ok || rec.Kind != kind {
		return err
	}
	return (&Notice{Path: path}).MayRun()
}

// MayRun implements ports.Refusals.
func (n *Notice) MayRun() error {
	if err := os.Remove(n.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("refusal: end the record: %w", err)
	}
	return nil
}

func (n *Notice) now() time.Time {
	if n.Now == nil {
		return time.Now().UTC()
	}
	return n.Now().UTC()
}

func (n *Notice) log() ports.Logger {
	if n.Log == nil {
		return obs.Discard()
	}
	return n.Log
}

// Read is the record at path; ok is false when the box refuses nothing. It
// reads a regular file only, never through a link, never blocking on a
// pipe, and at most maxRecord bytes.
func Read(path string) (Record, bool, error) {
	f, err := openRecord(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("refusal: read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Record{}, false, fmt.Errorf("refusal: read %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return Record{}, false, fmt.Errorf("refusal: read %s: %w", path, errNotARecord)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil {
		return Record{}, false, fmt.Errorf("refusal: read %s: %w", path, err)
	}
	if len(raw) > maxRecord {
		return Record{}, false, fmt.Errorf("refusal: read %s: larger than %d bytes", path, maxRecord)
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Record{}, false, fmt.Errorf("refusal: read %s: %w", path, err)
	}
	return rec, true, nil
}

// save writes the record whole or not at all: a temporary file beside it,
// renamed over it, so a link at the path is replaced, never written
// through. The directory is kiln's, made private; one that is a link is
// refused.
func (n *Notice) save(rec Record) error {
	dir := filepath.Dir(n.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("refusal: %s is not a directory of kiln's", dir)
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".refusal-*")
	if err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("refusal: write %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	if err := os.Rename(name, n.Path); err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	return nil
}

// Package refusal tells the forge, and the box's operator, that a box
// refuses to build (#351).
//
// A guard that refuses trusted runs until an operator has looked is right
// to refuse; what went wrong on 2026-12-22 is that nobody heard. Every box
// on a machine exited on every tick for two hours, and a pull request
// without a check looks like a slow queue. Here a refused commit gets kiln's
// prove check, failed, with the reason in general terms, and its warden
// status as pending where the repository's warden config (on the box's
// watched branch, never the commit's own) turns one on and none is there
// yet; and the box keeps a record its operator's commands read.
//
// Everything goes through the forge's API: the tools on the machine may be
// what changed, so a refused box runs none of them.
package refusal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// FileName is the record's name, next to the box's ledger.
const FileName = "refusal.json"

// maxTold bounds the commits a record remembers telling: enough for every
// head a box watches, never a file that grows for good.
const maxTold = 256

// Forge is what a refused box asks the forge: a commit's statuses and its
// warden config, by API.
type Forge interface {
	// FileAt is the file at path in ref (a commit id or a branch); found
	// is false when it has none.
	FileAt(ctx context.Context, ref, path string) ([]byte, bool, error)
	CommitStatus(ctx context.Context, sha, statusContext string) (string, bool, error)
	CreateStatus(ctx context.Context, sha, state, statusContext, description string) error
}

// Record is what a box keeps about its refusal: which, since when, and the
// commits it told.
type Record struct {
	ports.Refusal
	Since time.Time `json:"since"`
	Told  []string  `json:"told,omitempty"`
}

// Notice is ports.Refusals on a forge. Checks or Forge may be nil, for a
// box without a token or repository: the refusal is then recorded only.
type Notice struct {
	Checks ports.Reporter
	Forge  Forge
	// Path is the record: FileName in the ledger's directory.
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
}

var _ ports.Refusals = (*Notice)(nil)

// PathFor is the record of the box whose ledger is at ledger.
func PathFor(ledger string) string { return filepath.Join(filepath.Dir(ledger), FileName) }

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

func (n *Notice) note(r ports.Refusal) (Record, error) {
	rec, ok, err := Read(n.Path)
	if err != nil {
		return Record{}, err
	}
	if ok && rec.Kind == r.Kind {
		return rec, nil
	}
	rec = Record{Refusal: r, Since: n.now()}
	return rec, n.save(rec)
}

// Refused implements ports.Refusals.
func (n *Notice) Refused(ctx context.Context, sha string, r ports.Refusal) error {
	rec, err := n.note(r)
	if err != nil {
		return err
	}
	if slices.Contains(rec.Told, sha) {
		return nil
	}
	if n.Checks != nil {
		if err := n.Checks.Complete(ctx, ports.NameProve, sha, ports.ConclusionFailure, checkTitle, checkSummary(r)); err != nil {
			return fmt.Errorf("refusal: tell %s: %w", sha, err)
		}
	}
	if n.Forge != nil {
		if err := n.wardenPending(ctx, sha); err != nil {
			return fmt.Errorf("refusal: warden status of %s: %w", sha, err)
		}
	}
	rec.Told = append(rec.Told, sha)
	if len(rec.Told) > maxTold {
		rec.Told = rec.Told[len(rec.Told)-maxTold:]
	}
	return n.save(rec)
}

// wardenPending posts warden's status as pending on sha, under the context
// the trusted branch's config names, only where that config turns the
// status on and nothing is posted under it on sha: warden's run replaces
// it, and a status warden never posts would wait for good.
func (n *Notice) wardenPending(ctx context.Context, sha string) error {
	if n.StatusFrom == "" {
		return nil
	}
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
// covers only that guard passed, which says nothing of the others.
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

// Read is the record at path; ok is false when the box refuses nothing.
func Read(path string) (Record, bool, error) {
	body, err := os.ReadFile(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("refusal: read %s: %w", path, err)
	}
	var rec Record
	if err := json.Unmarshal(body, &rec); err != nil {
		return Record{}, false, fmt.Errorf("refusal: read %s: %w", path, err)
	}
	return rec, true, nil
}

// save writes the record whole or not at all. It is readable by whoever
// may read the box's directory: it says nothing the forge does not show.
func (n *Notice) save(rec Record) error {
	dir := filepath.Dir(n.Path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".refusal-*.json")
	if err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(append(body, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("refusal: write %s: %w", name, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("refusal: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	if err := os.Rename(name, n.Path); err != nil {
		return fmt.Errorf("refusal: %w", err)
	}
	return nil
}

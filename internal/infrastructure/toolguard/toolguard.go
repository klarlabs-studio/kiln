// Package toolguard watches the binaries a trusted run could execute that an
// untrusted run, running as the same user, could replace (#167).
//
// A fork's gate on macOS runs as the box user with no confinement. The box
// PATH puts directories that user can write (~/.local/bin, ~/bin,
// ~/.cargo/bin, a Go bin directory, a Homebrew prefix) ahead of /usr/bin, so
// the gate can drop a `git` there that the next trusted run executes with
// its secrets. kiln pins the binaries it starts itself to absolute paths at
// boot (execx.Resolve), but the tools it starts resolve their own children
// (goreleaser runs git and go, warden runs go) through the same PATH. So
// every entry of every such directory is recorded when an untrusted run
// starts, and a trusted run refuses to start while anything has appeared or
// changed since.
//
// Every run without secrets is watched while it runs. For a run whose head
// is untrusted (a fork's), the record also stays after it finishes: a
// process the gate left behind, or a login item it installed, can plant
// later, and only a baseline that outlives the run sees that. A same-repo
// pull request's author can push to the repository anyway, so that record
// is cleared when the run finishes clean. The cost of the lasting record is
// that an operator's own `brew upgrade` after a fork run stops trusted runs
// until they acknowledge it with `kiln box ack-tools`, which the refusal
// names.
//
// A symlink re-created pointing at the same, untouched file (an updater's
// relink: same resolved path, same device, inode, size, mtime and ctime) is
// not a change; anything else about a link that differs is (#173, ADR
// 0007).
//
// On macOS, a recorded binary replaced by its vendor's update (Claude Code,
// Docker Desktop, Ollama) is not a change either, when the operator trusts
// the vendor's Developer ID team. The guard opens the new file once, checks
// its code against its code directory, and has codesign verify that code
// directory, by cdhash, as notarized, hardened and signed by that team
// under the recorded identifier; an app bundle may not go back to an older
// version. It is then recorded in place of the old one. Everything else
// still refuses (#224, ADR 0014).
//
// The structural fix is to run untrusted builds in a disposable VM (Lima),
// with the host signing only the digest the VM produced: then there is no
// shared user to plant as.
package toolguard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// Guard implements ports.ToolGuard.
type Guard struct {
	// StateDir holds one record per box: fingerprints of what was there
	// when its last untrusted run started. Empty means
	// <user cache dir>/kiln/toolguard.
	StateDir string
	// PATH is the search path a trusted run resolves through. Its
	// directories the box user can write are watched.
	PATH string
	// Tools are the absolute paths kiln resolved its own binaries to. One
	// the box user can write is watched wherever it lives (KILN_WARDEN may
	// name a file outside PATH).
	Tools []string
	// Log hears about relinks (a link re-created pointing at the same,
	// untouched file, #173) and vendor updates (#224), which are let
	// through. Nil discards.
	Log ports.Logger
	// Verifier is the code-signing check that tells a vendor's update from
	// a plant (#224). Nil, as on every platform but macOS, treats every
	// changed binary as a change.
	Verifier Verifier
	// VendorTeams are the Developer ID teams whose updates the operator
	// lets through (KILN_TOOLGUARD_VENDOR_TEAMS). Empty, the default, lets
	// none through: every change refuses, as before #224.
	VendorTeams []string
}

// New builds a guard for this process's PATH and the given resolved tools,
// with the platform's code-signing check.
func New(stateDir string, tools []string) *Guard {
	return &Guard{StateDir: stateDir, PATH: os.Getenv("PATH"), Tools: tools, Verifier: PlatformVerifier()}
}

// stat is a fingerprint of one file as the kernel keeps it.
type stat struct {
	Mode  uint64 `json:"mode"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
	Ctime int64  `json:"ctime,omitempty"`
	Ino   uint64 `json:"ino,omitempty"`
	Dev   uint64 `json:"dev,omitempty"`
}

// fingerprint is a path's own stat and, for a symlink, its target's: a
// Homebrew bin entry is a link into a Cellar the box user can also write.
type fingerprint struct {
	Self   stat `json:"self"`
	Target stat `json:"target"`
	// Resolved is the file a symlink resolves to, every link on the way
	// followed. Empty for anything else, for a dangling link, for a link
	// that changed while it was read, and in records taken before #173.
	Resolved string `json:"resolved,omitempty"`
	// Signer is the Developer ID team and identifier the file the path
	// runs (Resolved, or the path itself) was signed with when recorded.
	// Nil for a file without one (unsigned, ad hoc), on a platform without
	// a signature check, and in records taken before #224: such a file's
	// replacement is never a vendor update.
	Signer *Signer `json:"signer,omitempty"`
	// Update is set when this fingerprint was recorded by accepting a
	// vendor update: who it was accepted for and when. A box whose
	// operator does not trust that team treats the path as changed.
	Update *Acceptance `json:"update,omitempty"`
}

// Acceptance is one vendor update the guard accepted (#224).
type Acceptance struct {
	Team       string    `json:"team"`
	Identifier string    `json:"identifier"`
	Version    string    `json:"version,omitempty"`
	CDHash     string    `json:"cdhash"`
	At         time.Time `json:"at"`
}

// verdict is what became of one recorded path.
type verdict int

const (
	same verdict = iota
	// relinked: the link itself is new, but it resolves to the same path,
	// and the file there is the one recorded: same device and inode, same
	// size, mtime and ctime. ctime cannot be set by the box user, and every
	// write, chmod, rename or new hard link moves it, so the same file
	// means the same bytes. What a lookup executes has not changed (#173).
	relinked
	changedFile
)

// compare decides what became of a recorded path. It fails closed: a
// relink needs a resolved path on both sides, the same one, and the same
// resolved file; everything else that differs is a change.
func compare(was, now fingerprint) verdict {
	if was.Self == now.Self && was.Target == now.Target &&
		(was.Resolved == "" || was.Resolved == now.Resolved) {
		return same
	}
	if was.Resolved != "" && now.Resolved == was.Resolved &&
		identifies(was.Target) && identifies(now.Target) && now.Target == was.Target {
		return relinked
	}
	return changedFile
}

// identifies reports a stat that pins one file: an inode, and a change time
// the box user cannot set. Without both (stat_other has neither), equal
// stats do not show the same bytes, and a relink cannot be told from a plant.
func identifies(s stat) bool {
	return s.Ino != 0 && s.Ctime != 0
}

type record struct {
	Repo    string    `json:"repo"`
	Started time.Time `json:"started"`
	// Finished is when a run that left its record finished; zero while it
	// runs, and in records taken before #173.
	Finished time.Time `json:"finished,omitzero"`
	// Lasting marks the record of a run whose head was untrusted: it stays
	// after the run, as the baseline trusted runs are checked against.
	Lasting    bool             `json:"lasting"`
	RunID      string           `json:"run_id,omitempty"`
	Outcome    ports.RunOutcome `json:"outcome,omitempty"`
	Unobserved string           `json:"unobserved,omitempty"`
	// Acknowledged is when the operator accepted this record's files as
	// its baseline (kiln box ack-tools re-took a fork's record): no run was
	// observed here, and Finished stays zero. Zero for a record a run took,
	// and in records acknowledged before #179, which set Finished to Started.
	Acknowledged time.Time `json:"acknowledged,omitzero"`
	// ReplacedRun is the run whose record the acknowledgement replaced;
	// empty when that record named none.
	ReplacedRun string `json:"replaced_run,omitempty"`
	// ReplacedBaseline marks an acknowledgement that replaced an earlier
	// accepted baseline; ReplacedRun then carries that baseline's.
	ReplacedBaseline bool                   `json:"replaced_baseline,omitempty"`
	Dirs             []string               `json:"dirs"`
	Tools            []string               `json:"tools,omitempty"`
	Files            map[string]fingerprint `json:"files"`
}

// Watch implements ports.ToolGuard.
func (g *Guard) Watch(ctx context.Context, repoDir, runID string, untrustedHead bool) (ports.ToolWatch, error) {
	if err := g.Verify(ctx); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	path, err := g.recordPath(abs, untrustedHead)
	if err != nil {
		return nil, err
	}
	var tools []string
	for _, tool := range g.Tools {
		if filepath.IsAbs(tool) && userWritable(tool) {
			tools = append(tools, tool)
		}
	}
	rec, err := snapshot(ctx, abs, untrustedHead, g.dirs(), tools, g.Verifier != nil)
	if err != nil {
		return nil, err
	}
	rec.RunID = runID
	if err := rec.write(path); err != nil {
		return nil, err
	}
	return &watch{rec: rec, path: path, g: g}, nil
}

func (g *Guard) log() ports.Logger {
	if g.Log == nil {
		return ports.DiscardLogger()
	}
	return g.Log
}

// write replaces the record at path whole, under the record's lock: every
// box reads every record, and a check that accepts a vendor update writes
// one, so a reader must never see half of one, nor a check write back an
// older record over one taken since.
func (r record) write(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	unlock, err := lockRecord(path)
	if err != nil {
		return err
	}
	defer unlock()
	return r.writeLocked(path)
}

// writeLocked is write for a caller that holds the record's lock.
func (r record) writeLocked(path string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".record-*")
	if err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("toolguard: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	return nil
}

// Verify implements ports.ToolGuard.
//
// Every box's record is read, not only this one's: the directories are the
// user's, so one box's fork reaches every other box's trusted runs, and so
// does an untrusted run outside every box. Every record that shows a change
// is named, not only the first.
//
// A vendor update it accepts is written to the record it was seen in, so the
// signature is checked once, and the new binary is the baseline from then
// on.
func (g *Guard) Verify(ctx context.Context) error {
	paths, err := g.records()
	if err != nil {
		return err
	}
	var held []heldRecord
	for _, path := range paths {
		rec, err := load(path)
		if err != nil {
			return err
		}
		d, err := rec.changed(ctx, g)
		if err != nil {
			return err
		}
		logRelinks(g.log(), rec, path, d.relinks)
		logUpdates(g.log(), rec, path, d.updates)
		if err := persistUpdates(path, rec, d.updates); err != nil {
			return err
		}
		if len(d.changes) > 0 {
			held = append(held, heldRecord{rec: rec, path: path, changes: d.changes})
		}
	}
	if len(held) > 0 {
		return refusal(held)
	}
	return nil
}

func logRelinks(log ports.Logger, rec record, path string, relinks []string) {
	if len(relinks) == 0 {
		return
	}
	log.Info("toolguard: relink, not a plant: a link was re-created pointing at the same, unchanged file",
		"links", relinks, "record", path, "repo", rec.Repo)
}

func logUpdates(log ports.Logger, rec record, path string, updates []update) {
	for _, u := range updates {
		a := u.now.Update
		log.Info("toolguard: vendor update, not a plant: a recorded binary was replaced by the same trusted "+
			"Developer ID team's notarized code under the same identifier; recorded in its place",
			"path", u.path, "file", u.file, "team", a.Team, "identifier", a.Identifier,
			"version", a.Version, "cdhash", a.CDHash, "record", path, "repo", rec.Repo)
	}
}

// persistUpdates writes accepted updates to the record at path, read as
// rec. Every box checks every record, so the file is read again first: one
// re-taken since (a fork run started) or already updated by another box is
// left as it is, and only a path still recorded as it was is changed.
func persistUpdates(path string, rec record, updates []update) error {
	if len(updates) == 0 {
		return nil
	}
	unlock, err := lockRecord(path)
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := load(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !cur.Started.Equal(rec.Started) || cur.Repo != rec.Repo {
		return nil
	}
	n := 0
	for _, u := range updates {
		if fp, ok := cur.Files[u.path]; ok && sameFile(fp, u.was) {
			cur.Files[u.path] = u.now
			n++
		}
	}
	if n == 0 {
		return nil
	}
	return cur.writeLocked(path)
}

// sameFile reports two fingerprints of one unchanged path.
func sameFile(a, b fingerprint) bool {
	return a.Self == b.Self && a.Target == b.Target && a.Resolved == b.Resolved
}

// heldRecord is one record that shows a change, and the changes.
type heldRecord struct {
	rec     record
	path    string
	changes []change
}

func refusal(held []heldRecord) error {
	var b strings.Builder
	var all []string
	for _, h := range held {
		for _, c := range h.changes {
			all = append(all, c.path)
		}
	}
	fmt.Fprintf(&b, "%s, in a directory the box user can write, is new or different since an untrusted run "+
		"recorded it, and a trusted run would execute it with its secrets.", strings.Join(all, ", "))
	for _, h := range held {
		fmt.Fprintf(&b, " Record %s: %s", h.path, h.rec.origin())
		parts := make([]string, 0, len(h.changes))
		for _, c := range h.changes {
			parts = append(parts, c.path+" ("+h.rec.when(c.at)+")")
		}
		fmt.Fprintf(&b, "; changed: %s. See exactly what changed, accepting nothing, with "+
			"`kiln box tools-report --dir %s`; accept it with `kiln box ack-tools --dir %s`.",
			strings.Join(parts, ", "), h.rec.Repo, h.rec.Repo)
	}
	b.WriteString(" If you put it there yourself (brew upgrade, go install, cargo install, a self-updater), " +
		"acknowledge it so (or with --all, after an upgrade every box sees). " +
		"Otherwise treat the box as compromised: remove it and rotate the credentials the box holds, then acknowledge. " +
		"A box PATH without user-writable directories (it is captured by kiln box install) avoids this")
	return fmt.Errorf("%w: %s", ports.ErrToolTampered, b.String())
}

// origin says what took the record: a run, from its start to its finish, or
// the operator accepting a baseline (#179).
func (r record) origin() string {
	switch {
	case !r.Acknowledged.IsZero():
		return fmt.Sprintf("a baseline accepted by the operator for %s at %s, %s", r.Repo,
			r.Acknowledged.Format(time.RFC3339), r.replacing())
	case r.looksAccepted():
		return fmt.Sprintf("taken for %s at %s; it looks like a baseline the operator accepted, "+
			"though the record does not say so itself", r.Repo, r.Started.Format(time.RFC3339))
	}
	out := fmt.Sprintf("the untrusted run in %s started at %s", r.Repo, r.Started.Format(time.RFC3339))
	if !r.Finished.IsZero() {
		out += " and finished at " + r.Finished.Format(time.RFC3339)
	}
	return out
}

// replacing names the run whose record an acknowledgement replaced.
func (r record) replacing() string {
	switch {
	case r.ReplacedBaseline && r.ReplacedRun != "":
		return "replacing an earlier accepted baseline, which replaced run " + r.ReplacedRun + "'s record"
	case r.ReplacedBaseline:
		return "replacing an earlier accepted baseline"
	case r.ReplacedRun == "":
		return "replacing a record that named no run"
	default:
		return "replacing run " + r.ReplacedRun + "'s record"
	}
}

// looksAccepted reports a record acknowledged before acknowledgements were
// recorded (#179): no run, and a finish equal to its start, as the old
// acknowledgement wrote it. A run's own finish is never its start.
func (r record) looksAccepted() bool {
	return r.Acknowledged.IsZero() && r.RunID == "" && !r.Finished.IsZero() && r.Finished.Equal(r.Started)
}

// when says whether a change came while the run was going or after it, or,
// for an accepted baseline, after it was accepted.
// at is the kernel's change time of what is there now, which the box user
// cannot set back; a change after the finish was made by another process:
// a self-updater, an upgrade, or something the run left behind.
func (r record) when(at time.Time) string {
	stamp := at.UTC().Format(time.RFC3339)
	switch {
	case !r.Acknowledged.IsZero():
		if at.After(r.Acknowledged) {
			return "after the baseline was accepted, at " + stamp
		}
		return "at or before the baseline was accepted, at " + stamp
	case r.looksAccepted():
		if at.After(r.Started) {
			return "after that baseline was taken, at " + stamp
		}
		return "at or before that baseline was taken, at " + stamp
	case r.Finished.IsZero():
		return "during that run or since: it recorded no finish"
	case !at.After(r.Finished):
		return "during that run"
	default:
		return "after that run finished, at " + stamp
	}
}

type watch struct {
	rec  record
	path string
	g    *Guard
}

// Finish implements ports.ToolWatch. A fork's record stays: it is the
// baseline every trusted run is checked against until the next fork run.
// Any other run's goes once it finished clean; one that planted keeps it,
// so trusted runs refuse until the operator acknowledges.
//
// A vendor update during the run is no change: it is recorded, and the run
// is not failed for it.
//
// The record keeps how the run ended. A comparison that cannot be made
// leaves the record, with why, as evidence that the end was not observed:
// it refuses as before, and is no longer indistinguishable from a run still
// going (#179).
func (w *watch) Finish(ctx context.Context, outcome ports.RunOutcome) ([]string, error) {
	w.rec.Outcome = outcome
	d, err := w.rec.changed(ctx, w.g)
	if err != nil {
		w.rec.Unobserved = "the comparison at the run's end failed: " + err.Error()
		if werr := w.rec.write(w.path); werr != nil {
			return nil, errors.Join(err, werr)
		}
		return nil, err
	}
	logRelinks(w.g.log(), w.rec, w.path, d.relinks)
	logUpdates(w.g.log(), w.rec, w.path, d.updates)
	for _, u := range d.updates {
		w.rec.Files[u.path] = u.now
	}
	w.rec.Finished = time.Now().UTC()
	if len(d.changes) > 0 {
		return pathsOf(d.changes), w.rec.write(w.path)
	}
	if !w.rec.Lasting {
		if err := os.Remove(w.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("toolguard: %w", err)
		}
		return nil, nil
	}
	return nil, w.rec.write(w.path)
}

// Acked is one record an acknowledgement settled.
type Acked struct {
	// Repo is the box clone whose untrusted run took the record.
	Repo string
	// Changed are the paths accepted as they are now.
	Changed []string
}

// Ack accepts what appeared or changed since the records were taken: the
// operator's answer to a refusal, `kiln box ack-tools`. repoDir selects
// one box's records; empty selects every box's. A record that shows no change is left alone, so a run in flight
// keeps its watch. A fork's record is taken again, so it goes on watching
// from what is there now; any other run's is removed.
func (g *Guard) Ack(ctx context.Context, repoDir string) ([]Acked, error) {
	want := ""
	if repoDir != "" {
		abs, err := filepath.Abs(repoDir)
		if err != nil {
			return nil, fmt.Errorf("toolguard: %w", err)
		}
		want = abs
	}
	paths, err := g.records()
	if err != nil {
		return nil, err
	}
	var out []Acked
	for _, path := range paths {
		rec, err := load(path)
		if err != nil {
			return out, err
		}
		if want != "" && rec.Repo != want {
			continue
		}
		d, err := rec.changed(ctx, g)
		if err != nil {
			return out, err
		}
		if len(d.changes) == 0 {
			continue
		}
		if err := settle(ctx, rec, path, g.Verifier != nil); err != nil {
			return out, err
		}
		out = append(out, Acked{Repo: rec.Repo, Changed: pathsOf(d.changes)})
	}
	return out, nil
}

// settle replaces the record at path after an acknowledgement: a fork's is
// taken again, any other removed. The record as it was is kept first, under
// the record's lock, so what is archived is what is replaced (#314); if it
// cannot be kept, nothing is replaced.
func settle(ctx context.Context, rec record, path string, signers bool) error {
	var fresh record
	if rec.Lasting {
		var err error
		fresh, err = snapshot(ctx, rec.Repo, true, rec.Dirs, rec.Tools, signers)
		if err != nil {
			return err
		}
		// An accepted baseline, not a run observed to its end: no Finished
		// (#179). The comparison does not read either.
		fresh.Acknowledged = fresh.Started
		fresh.ReplacedRun = rec.RunID
		if !rec.Acknowledged.IsZero() {
			// An earlier accepted baseline: keep the run it replaced.
			fresh.ReplacedBaseline, fresh.ReplacedRun = true, rec.ReplacedRun
		}
	}
	unlock, err := lockRecord(path)
	if err != nil {
		return err
	}
	defer unlock()
	raw, err := os.ReadFile(path) //nolint:gosec // kiln's own state
	if errors.Is(err, fs.ErrNotExist) {
		return nil // gone since it was read: nothing to replace
	}
	if err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	if err := archive(path, raw, time.Now()); err != nil {
		return err
	}
	if !rec.Lasting {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("toolguard: %w", err)
		}
		return nil
	}
	return fresh.writeLocked(path)
}

// snapshot records every entry of dirs and every tool; with signers, also
// the Developer ID signer each one's file names.
func snapshot(ctx context.Context, repo string, lasting bool, dirs, tools []string, signers bool) (record, error) {
	rec := record{
		Repo: repo, Started: time.Now().UTC(), Lasting: lasting,
		Dirs: dirs, Tools: tools, Files: map[string]fingerprint{},
	}
	for _, dir := range dirs {
		entries, err := entries(dir)
		if err != nil {
			return record{}, err
		}
		for _, path := range entries {
			if err := rec.add(ctx, path, signers); err != nil {
				return record{}, err
			}
		}
	}
	for _, tool := range tools {
		if err := rec.add(ctx, tool, signers); err != nil {
			return record{}, err
		}
	}
	return rec, nil
}

func (r record) add(ctx context.Context, path string, signers bool) error {
	fp, ok, err := fingerprintOf(path)
	if err != nil {
		return err
	}
	if ok && signers {
		fp = withSigner(ctx, path, fp)
	}
	if ok {
		r.Files[path] = fp
	}
	return nil
}

// withSigner adds to fp the Developer ID signer of the file path runs, as
// its embedded signature names it. It is not checked here: what a record
// names only selects the team and identifier a replacement must be signed
// with, and the replacement is what is checked.
func withSigner(ctx context.Context, path string, fp fingerprint) fingerprint {
	file := fp.runs(path)
	if file == "" {
		return fp
	}
	if s, ok := embeddedSigner(ctx, file); ok {
		fp.Signer = &s
	}
	return fp
}

// runs is the file a lookup of path executes: path itself for a regular
// file, the resolved file for a link read whole, and "" for anything else
// (a dangling link, one swapped while read, a directory).
func (f fingerprint) runs(path string) string {
	switch {
	case f.Self.isLink() && f.Resolved != "" && f.Target.isRegular():
		return f.Resolved
	case f.Self.isRegular():
		return path
	default:
		return ""
	}
}

// change is one path that is new or different, and when the kernel last
// saw it change.
type change struct {
	path string
	at   time.Time
}

func pathsOf(changes []change) []string {
	out := make([]string, 0, len(changes))
	for _, c := range changes {
		out = append(out, c.path)
	}
	return out
}

// update is a recorded binary a vendor update replaced: what was recorded,
// and what is there now, with its checked signer.
type update struct {
	path string
	// file is the file path runs now.
	file     string
	was, now fingerprint
}

// diff is what became of a record's paths.
type diff struct {
	// changes are new or different, sorted.
	changes []change
	// relinks are links re-created pointing at the same, untouched file.
	relinks []string
	// updates are binaries a vendor update replaced, sorted by path.
	updates []update
}

// changed lists what exists now and either was not there when the record
// was taken or is not the file it was, sorted, and apart from those the
// links that were re-created pointing at the same, untouched file, and the
// binaries replaced by a vendor update. Something that disappeared is not
// listed: a missing entry cannot be executed, and the lookup falls through
// to a later directory that is watched too or that the box user cannot
// write.
func (r record) changed(ctx context.Context, g *Guard) (diff, error) {
	candidates := map[string]bool{}
	for path := range r.Files {
		candidates[path] = true
	}
	for _, dir := range r.Dirs {
		entries, err := entries(dir)
		if err != nil {
			return diff{}, err
		}
		for _, path := range entries {
			candidates[path] = true
		}
	}
	var d diff
	for path := range candidates {
		now, ok, err := fingerprintOf(path)
		if err != nil {
			return diff{}, err
		}
		if !ok {
			continue
		}
		was, known := r.Files[path]
		switch {
		case !known:
			d.changes = append(d.changes, change{path: path, at: now.changedAt()})
		case compare(was, now) != changedFile && was.Update != nil && !g.trusts(was.Update.Team):
			// Another box accepted it, for a team this box's operator
			// did not name.
			d.changes = append(d.changes, change{path: path, at: was.Update.At})
		case compare(was, now) == relinked:
			d.relinks = append(d.relinks, path)
		case compare(was, now) == changedFile:
			if u, ok := g.vendorUpdate(ctx, path, was, now); ok {
				d.updates = append(d.updates, u)
				continue
			}
			d.changes = append(d.changes, change{path: path, at: now.changedAt()})
		}
	}
	slices.SortFunc(d.changes, func(a, b change) int { return strings.Compare(a.path, b.path) })
	slices.Sort(d.relinks)
	slices.SortFunc(d.updates, func(a, b update) int { return strings.Compare(a.path, b.path) })
	return d, nil
}

// checkTimeout bounds one vendor-update check: hashing the code (0.16 s for
// Claude Code's 200 MB) and codesign with its online notarization check.
const checkTimeout = 3 * time.Minute

// lockWait is how long a record write waits for another process's lock on
// the record before it refuses. A process an untrusted run left behind can
// take the lock and keep it; the guard must not wait for it for ever.
var lockWait = 30 * time.Second

// trusts reports a team the operator named.
func (g *Guard) trusts(team string) bool { return slices.Contains(g.VendorTeams, team) }

// vendorUpdate decides whether a recorded binary that changed was replaced
// by its vendor's update (#224). It fails closed at every step:
//
//   - the recorded file named a Developer ID signer, of a team the
//     operator trusts;
//   - the file path runs now is opened once, without blocking, and its
//     descriptor is the file fingerprinted;
//   - from that descriptor, every code page and sealed blob matches the
//     code directories, which name the same team and identifier, with the
//     hardened runtime; an app bundle's sealed version is not lower;
//   - codesign verifies the file at that path against the Developer ID
//     anchor, team, identifier, notarization and the cdhashes read, so
//     whatever it read carried the code directory the bytes were checked
//     against;
//   - afterwards, the descriptor's file is unchanged and the path still
//     leads to it.
func (g *Guard) vendorUpdate(ctx context.Context, path string, was, now fingerprint) (update, bool) {
	if g.Verifier == nil || was.Signer == nil {
		return update{}, false
	}
	// One deadline for the whole check, whatever the caller's context: the
	// file is the box user's, and so is how long hashing it takes.
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	log := g.log()
	refuse := func(why string, kv ...any) (update, bool) {
		log.Warn("toolguard: a recorded vendor binary changed, and the new one is not accepted as its update: "+why,
			append([]any{"path", path, "team", was.Signer.Team, "identifier", was.Signer.Identifier}, kv...)...)
		return update{}, false
	}
	if !g.trusts(was.Signer.Team) {
		return refuse("its team is not one the operator trusts (KILN_TOOLGUARD_VENDOR_TEAMS, " +
			"kiln box install --trust-vendor-team)")
	}
	file := now.runs(path)
	pinned := now.Self
	if now.Self.isLink() {
		pinned = now.Target
	}
	if file == "" || !identifies(now.Self) || !identifies(pinned) {
		return update{}, false
	}
	f, st, err := openBinary(file)
	if err != nil {
		return update{}, false
	}
	defer func() { _ = f.Close() }()
	if st != pinned {
		return update{}, false
	}
	id, err := inspect(ctx, f, file, st.Size, true)
	if err != nil {
		return refuse("its code does not check out", "file", file, "err", err)
	}
	if !id.signer.sameVendor(*was.Signer) || id.flags&(csAdhoc|csLinkerSigned) != 0 {
		return update{}, false
	}
	if id.flags&csRuntime == 0 {
		return refuse("it does not have the hardened runtime", "file", file)
	}
	if was.Signer.Bundle {
		if order, ok := compareVersions(id.signer.Version, was.Signer.Version); !id.signer.Bundle || !ok || order < 0 {
			return refuse("an app bundle may not go back to an older or unreadable version", "file", file,
				"recorded", was.Signer.Version, "version", id.signer.Version)
		}
	}
	req, err := requirement(id.signer, id.cdhashes)
	if err != nil {
		return refuse("no requirement can be written for it", "err", err)
	}
	if err := g.Verifier.Verify(ctx, file, id.arch, req); err != nil {
		return refuse("codesign did not verify it", "file", file, "err", err)
	}
	if after, err := fstat(f); err != nil || after != pinned {
		return refuse("it changed while it was checked", "file", file)
	}
	if again, ok, err := fingerprintOf(path); err != nil || !ok || !sameFile(again, now) {
		return refuse("the path changed while it was checked", "file", file)
	}
	signer := id.signer
	now.Signer = &signer
	now.Update = &Acceptance{
		Team: signer.Team, Identifier: signer.Identifier, Version: signer.Version,
		CDHash: hex.EncodeToString(id.cdhashes[0]), At: time.Now().UTC(),
	}
	return update{path: path, file: file, was: was, now: now}, true
}

// AcceptedUpdate is a vendor update a record holds: the path, the file it
// runs, and the acceptance.
type AcceptedUpdate struct {
	Repo   string
	Record string
	Path   string
	File   string
	Acceptance
}

// Updates lists the vendor updates the records hold, for one box's
// records (repoDir) or every box's (empty): what the guard let through
// without an acknowledgement, until the next record is taken.
func (g *Guard) Updates(repoDir string) ([]AcceptedUpdate, error) {
	want := ""
	if repoDir != "" {
		abs, err := filepath.Abs(repoDir)
		if err != nil {
			return nil, fmt.Errorf("toolguard: %w", err)
		}
		want = abs
	}
	paths, err := g.records()
	if err != nil {
		return nil, err
	}
	var out []AcceptedUpdate
	for _, path := range paths {
		rec, err := load(path)
		if err != nil {
			return nil, err
		}
		if want != "" && rec.Repo != want {
			continue
		}
		for p, fp := range rec.Files {
			if fp.Update == nil {
				continue
			}
			out = append(out, AcceptedUpdate{Repo: rec.Repo, Record: path, Path: p, File: fp.runs(p), Acceptance: *fp.Update})
		}
	}
	slices.SortFunc(out, func(a, b AcceptedUpdate) int {
		return strings.Compare(a.Record+a.Path, b.Record+b.Path)
	})
	return out, nil
}

// changedAt is the latest kernel change time of the path and the file it
// resolves to.
func (f fingerprint) changedAt() time.Time {
	at := max(f.Self.Ctime, f.Self.Mtime, f.Target.Ctime, f.Target.Mtime)
	return time.Unix(0, at).UTC()
}

// fingerprintOf reads path and, for a symlink, the file it resolves to.
//
// The link is read twice, before and after it is followed. A link that was
// swapped in between pairs one link's entry with another's target: its
// resolved path is left empty, so it can never pass as a relink.
func fingerprintOf(path string) (fingerprint, bool, error) {
	self, ok, err := lstat(path)
	if err != nil || !ok {
		return fingerprint{}, ok, toolErr(err)
	}
	if afterLstat != nil {
		afterLstat(path)
	}
	fp := fingerprint{Self: self}
	if !self.isLink() {
		return fp, true, nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		// A dangling link is recorded as itself.
		return fp, true, nil //nolint:nilerr // dangling: nothing to follow
	}
	t, ok, err := lstat(target)
	if err != nil || !ok {
		return fp, true, nil //nolint:nilerr // gone between resolving and reading
	}
	fp.Target = t
	again, ok, err := lstat(path)
	if err != nil || !ok || again != self {
		return fp, true, nil //nolint:nilerr // swapped while read: not a relink
	}
	fp.Resolved = target
	return fp, true, nil
}

// afterLstat, when set by a test, runs between reading a path's own entry
// and following it: the window a swap during the check would use.
var afterLstat func(path string)

func toolErr(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("toolguard: %w", err)
}

// entries are the paths in dir. A directory that does not exist has none:
// it is recorded anyway, so one created later is seen with what it holds.
func entries(dir string) ([]string, error) {
	des, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	out := make([]string, 0, len(des))
	for _, de := range des {
		out = append(out, filepath.Join(dir, de.Name()))
	}
	return out, nil
}

// Paths are what the guard watches: the PATH directories the box user can
// write, and the directory of the records (#262).
func (g *Guard) Paths() []string {
	paths := g.dirs()
	if dir, err := g.stateDir(); err == nil {
		paths = append(paths, dir)
	}
	return paths
}

// dirs are the absolute PATH directories the box user can write, or could
// create. A relative entry is resolved against whatever directory a command
// runs in, which kiln does not control, and is left out.
func (g *Guard) dirs() []string {
	var out []string
	for _, dir := range filepath.SplitList(g.PATH) {
		if !filepath.IsAbs(dir) {
			continue
		}
		dir = filepath.Clean(dir)
		if !slices.Contains(out, dir) && userWritable(dir) {
			out = append(out, dir)
		}
	}
	return out
}

// userWritable reports that the box user can put something at path: it can
// write path itself or any directory above it (and so rename it away and
// make a new one), following the path as written and as resolved. A path
// that does not exist yet counts when the user could create it.
func userWritable(path string) bool {
	chains := [][]string{ancestors(path)}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
		chains = append(chains, ancestors(resolved))
	}
	for _, chain := range chains {
		for _, p := range chain {
			if yes, _ := mine(p); yes {
				return true
			}
		}
	}
	return false
}

// ancestors are path and every directory above it, up to the root.
func ancestors(path string) []string {
	out := []string{filepath.Clean(path)}
	for {
		parent := filepath.Dir(out[len(out)-1])
		if parent == out[len(out)-1] {
			return out
		}
		out = append(out, parent)
	}
}

func load(path string) (record, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // kiln's own state file
	if err != nil {
		return record{}, fmt.Errorf("toolguard: %w", err)
	}
	var rec record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return record{}, fmt.Errorf("toolguard: %s: %w", path, err)
	}
	return rec, nil
}

func (g *Guard) stateDir() (string, error) {
	if g.StateDir != "" {
		return g.StateDir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("toolguard: %w", err)
	}
	return filepath.Join(base, "kiln", "toolguard"), nil
}

// records are every box's record files.
func (g *Guard) records() ([]string, error) {
	dir, err := g.stateDir()
	if err != nil {
		return nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	return paths, nil
}

// recordPath is a box's record: one for its last fork run, which lasts, and
// one for the run without secrets in flight, so a same-repo run's clean
// finish never clears the fork's baseline. It is written when the run
// starts, where every box reads it: a run outside every box is no
// exception, or a box's trusted run while it runs, or after it was killed,
// would not see what it planted (#175 review).
func (g *Guard) recordPath(abs string, untrustedHead bool) (string, error) {
	dir, err := g.stateDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	name := hex.EncodeToString(sum[:8])
	if !untrustedHead {
		name += "-run"
	}
	return filepath.Join(dir, name+".json"), nil
}

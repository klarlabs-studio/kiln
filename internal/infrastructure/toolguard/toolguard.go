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
// A recorded binary replaced by one signed with the same Developer ID team
// and signing identifier (a vendor's self-update: Claude Code, Docker
// Desktop, Ollama) is not a change either. The new file must pass
// `codesign --verify --strict` against that team and identifier, and is
// recorded in place of the old one. Unsigned, ad-hoc, other-team and
// other-identifier binaries still refuse (#224, ADR 0012).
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
	// Signatures tells a vendor's update from a plant (#224). Nil, as on
	// every platform but macOS, treats every changed binary as a change.
	Signatures Signatures
}

// New builds a guard for this process's PATH and the given resolved tools,
// with the platform's code-signing check.
func New(stateDir string, tools []string) *Guard {
	return &Guard{StateDir: stateDir, PATH: os.Getenv("PATH"), Tools: tools, Signatures: PlatformSignatures()}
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
	Lasting bool                   `json:"lasting"`
	Dirs    []string               `json:"dirs"`
	Tools   []string               `json:"tools,omitempty"`
	Files   map[string]fingerprint `json:"files"`
}

// Watch implements ports.ToolGuard.
func (g *Guard) Watch(ctx context.Context, repoDir string, untrustedHead bool) (ports.ToolWatch, error) {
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
	rec, err := snapshot(abs, untrustedHead, g.dirs(), tools, g.Signatures)
	if err != nil {
		return nil, err
	}
	if err := rec.write(path); err != nil {
		return nil, err
	}
	return &watch{rec: rec, path: path, log: g.log(), sigs: g.Signatures}, nil
}

func (g *Guard) log() ports.Logger {
	if g.Log == nil {
		return ports.DiscardLogger()
	}
	return g.Log
}

// write replaces the record at path whole: every box reads every record,
// and a check that accepts a vendor update writes one, so a reader must
// never see half of one.
func (r record) write(path string) error {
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
		d, err := rec.changed(ctx, g.Signatures, g.log())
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
		log.Info("toolguard: vendor update, not a plant: a recorded binary was replaced by one "+
			"validly signed with the same Developer ID team and identifier; recorded in its place",
			"path", u.path, "file", u.file, "team", u.now.Signer.Team, "identifier", u.now.Signer.Identifier,
			"record", path, "repo", rec.Repo)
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
	return cur.write(path)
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
		fmt.Fprintf(&b, " Record %s: the untrusted run in %s started at %s", h.path, h.rec.Repo,
			h.rec.Started.Format(time.RFC3339))
		if !h.rec.Finished.IsZero() {
			fmt.Fprintf(&b, " and finished at %s", h.rec.Finished.Format(time.RFC3339))
		}
		parts := make([]string, 0, len(h.changes))
		for _, c := range h.changes {
			parts = append(parts, c.path+" ("+h.rec.when(c.at)+")")
		}
		fmt.Fprintf(&b, "; changed: %s. Accept it with `kiln box ack-tools --dir %s`.",
			strings.Join(parts, ", "), h.rec.Repo)
	}
	b.WriteString(" If you put it there yourself (brew upgrade, go install, cargo install, a self-updater), " +
		"acknowledge it so (or with --all, after an upgrade every box sees). " +
		"Otherwise treat the box as compromised: remove it and rotate the credentials the box holds, then acknowledge. " +
		"A box PATH without user-writable directories (it is captured by kiln box install) avoids this")
	return fmt.Errorf("%w: %s", ports.ErrToolTampered, b.String())
}

// when says whether a change came while the run was going or after it.
// at is the kernel's change time of what is there now, which the box user
// cannot set back; a change after the finish was made by another process:
// a self-updater, an upgrade, or something the run left behind.
func (r record) when(at time.Time) string {
	switch {
	case r.Finished.IsZero():
		return "during that run or since: it recorded no finish"
	case !at.After(r.Finished):
		return "during that run"
	default:
		return "after that run finished, at " + at.UTC().Format(time.RFC3339)
	}
}

type watch struct {
	rec  record
	path string
	log  ports.Logger
	sigs Signatures
}

// Finish implements ports.ToolWatch. A fork's record stays: it is the
// baseline every trusted run is checked against until the next fork run.
// Any other run's goes once it finished clean; one that planted keeps it,
// so trusted runs refuse until the operator acknowledges.
//
// A vendor update during the run is no change: it is recorded, and the run
// is not failed for it.
func (w *watch) Finish() ([]string, error) {
	d, err := w.rec.changed(context.Background(), w.sigs, w.log)
	if err != nil {
		return nil, err
	}
	logRelinks(w.log, w.rec, w.path, d.relinks)
	logUpdates(w.log, w.rec, w.path, d.updates)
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
		d, err := rec.changed(ctx, g.Signatures, g.log())
		if err != nil {
			return out, err
		}
		if len(d.changes) == 0 {
			continue
		}
		if err := settle(rec, path, g.Signatures); err != nil {
			return out, err
		}
		out = append(out, Acked{Repo: rec.Repo, Changed: pathsOf(d.changes)})
	}
	return out, nil
}

func settle(rec record, path string, sigs Signatures) error {
	if !rec.Lasting {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("toolguard: %w", err)
		}
		return nil
	}
	fresh, err := snapshot(rec.Repo, true, rec.Dirs, rec.Tools, sigs)
	if err != nil {
		return err
	}
	fresh.Finished = fresh.Started
	return fresh.write(path)
}

func snapshot(repo string, lasting bool, dirs, tools []string, sigs Signatures) (record, error) {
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
			if err := rec.add(path, sigs); err != nil {
				return record{}, err
			}
		}
	}
	for _, tool := range tools {
		if err := rec.add(tool, sigs); err != nil {
			return record{}, err
		}
	}
	return rec, nil
}

func (r record) add(path string, sigs Signatures) error {
	fp, ok, err := fingerprintOf(path)
	if err != nil {
		return err
	}
	if ok {
		r.Files[path] = withSigner(path, fp, sigs)
	}
	return nil
}

// withSigner adds to fp the Developer ID signer of the file path runs, as
// its embedded signature names it. It is not checked here: what a record
// names only selects the team and identifier a replacement must be signed
// with, and the replacement is what is checked.
func withSigner(path string, fp fingerprint, sigs Signatures) fingerprint {
	if sigs == nil {
		return fp
	}
	file := fp.runs(path)
	if file == "" {
		return fp
	}
	if s, ok := sigs.Signer(file); ok {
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
func (r record) changed(ctx context.Context, sigs Signatures, log ports.Logger) (diff, error) {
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
		case compare(was, now) == relinked:
			d.relinks = append(d.relinks, path)
		case compare(was, now) == changedFile:
			if u, ok := vendorUpdate(ctx, sigs, log, path, was, now); ok {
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

// vendorUpdate decides whether a recorded binary that changed was replaced
// by its vendor's update (#224). It fails closed: the recorded file must
// have named a Developer ID signer; the file path runs now must name the
// same team and identifier, pass a strict signature check against them,
// and still be the file fingerprinted before the check, so a swap while
// codesign reads it is never accepted.
func vendorUpdate(ctx context.Context, sigs Signatures, log ports.Logger, path string, was, now fingerprint) (update, bool) {
	if sigs == nil || was.Signer == nil {
		return update{}, false
	}
	file := now.runs(path)
	if file == "" || !identifies(now.Self) || (now.Self.isLink() && !identifies(now.Target)) {
		return update{}, false
	}
	got, ok := sigs.Signer(file)
	if !ok || got != *was.Signer {
		return update{}, false
	}
	if err := sigs.Verify(ctx, file, got); err != nil {
		log.Warn("toolguard: a recorded vendor binary changed, and the new one did not pass the signature check",
			"path", path, "file", file, "team", got.Team, "identifier", got.Identifier, "err", err)
		return update{}, false
	}
	again, ok, err := fingerprintOf(path)
	if err != nil || !ok || !sameFile(again, now) {
		return update{}, false
	}
	now.Signer = &got
	return update{path: path, file: file, was: was, now: now}, true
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

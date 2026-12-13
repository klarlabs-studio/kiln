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
// 0007). A run outside every installed box keeps its lasting record to its
// own directory, unless it changed something while it ran.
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
	// Local is the directory of a run outside every installed box (a
	// developer's or an agent's checkout), empty for a box's. Such a run's
	// lasting record is kept to that directory: only trusted runs there are
	// checked against it, not every box on the host (#173). What changes
	// while it runs still reaches every box. Empty is the safe default:
	// records are host-wide.
	Local string
	// Log hears about relinks: a link re-created pointing at the same,
	// untouched file, which is let through (#173). Nil discards.
	Log ports.Logger
}

// New builds a guard for this process's PATH and the given resolved tools.
func New(stateDir string, tools []string) *Guard {
	return &Guard{StateDir: stateDir, PATH: os.Getenv("PATH"), Tools: tools}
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
		was.Target != (stat{}) && now.Target == was.Target {
		return relinked
	}
	return changedFile
}

type record struct {
	Repo    string    `json:"repo"`
	Started time.Time `json:"started"`
	// Finished is when a run that left its record finished; zero while it
	// runs, and in records taken before #173.
	Finished time.Time `json:"finished,omitzero"`
	// Lasting marks the record of a run whose head was untrusted: it stays
	// after the run, as the baseline trusted runs are checked against.
	Lasting bool `json:"lasting"`
	// Local marks the record of a run outside every box, kept to its own
	// directory (#173).
	Local bool                   `json:"local,omitempty"`
	Dirs  []string               `json:"dirs"`
	Tools []string               `json:"tools,omitempty"`
	Files map[string]fingerprint `json:"files"`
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
	local := g.local(abs)
	path, err := g.recordPath(abs, untrustedHead, local)
	if err != nil {
		return nil, err
	}
	var tools []string
	for _, tool := range g.Tools {
		if filepath.IsAbs(tool) && userWritable(tool) {
			tools = append(tools, tool)
		}
	}
	rec, err := snapshot(abs, untrustedHead, local, g.dirs(), tools)
	if err != nil {
		return nil, err
	}
	if err := rec.write(path); err != nil {
		return nil, err
	}
	w := &watch{rec: rec, path: path, log: g.log()}
	if local {
		if w.hostPath, err = g.recordPath(abs, untrustedHead, false); err != nil {
			return nil, err
		}
	}
	return w, nil
}

// local reports that a record for repo is kept to it: the guard is a run
// outside every box, and repo is that run's own directory.
func (g *Guard) local(repo string) bool {
	if g.Local == "" {
		return false
	}
	own, err := filepath.Abs(g.Local)
	return err == nil && own == repo
}

func (g *Guard) log() ports.Logger {
	if g.Log == nil {
		return ports.DiscardLogger()
	}
	return g.Log
}

func (r record) write(path string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fmt.Errorf("toolguard: %w", err)
	}
	return nil
}

// Verify implements ports.ToolGuard.
//
// Every box's record is read, not only this one's: the directories are the
// user's, so one box's fork reaches every other box's trusted runs. A run
// outside a box also reads the records kept to its own directory. Every
// record that shows a change is named, not only the first.
func (g *Guard) Verify(context.Context) error {
	paths, err := g.records(false)
	if err != nil {
		return err
	}
	var held []heldRecord
	for _, path := range paths {
		rec, err := load(path)
		if err != nil {
			return err
		}
		changes, relinks, err := rec.changed()
		if err != nil {
			return err
		}
		logRelinks(g.log(), rec, path, relinks)
		if len(changes) > 0 {
			held = append(held, heldRecord{rec: rec, path: path, changes: changes})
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
		fmt.Fprintf(&b, " Record %s: the untrusted run in %s (%s) started at %s", h.path, h.rec.Repo,
			h.rec.where(), h.rec.Started.Format(time.RFC3339))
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

func (r record) where() string {
	if r.Local {
		return "a run outside every box"
	}
	return "a box"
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
	// hostPath is where the record of a run outside every box goes when it
	// shows a change: what changed is the user's, so every box refuses.
	hostPath string
	log      ports.Logger
}

// Finish implements ports.ToolWatch. A fork's record stays: it is the
// baseline every trusted run is checked against until the next fork run.
// Any other run's goes once it finished clean; one that planted keeps it,
// so trusted runs refuse until the operator acknowledges.
func (w *watch) Finish() ([]string, error) {
	changes, relinks, err := w.rec.changed()
	if err != nil {
		return nil, err
	}
	logRelinks(w.log, w.rec, w.path, relinks)
	w.rec.Finished = time.Now().UTC()
	if len(changes) > 0 {
		return pathsOf(changes), w.keep()
	}
	if !w.rec.Lasting {
		if err := os.Remove(w.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("toolguard: %w", err)
		}
		return nil, nil
	}
	return nil, w.rec.write(w.path)
}

// keep keeps the record of a run that changed something, host-wide.
func (w *watch) keep() error {
	if w.hostPath == "" {
		return w.rec.write(w.path)
	}
	w.rec.Local = false
	if err := w.rec.write(w.hostPath); err != nil {
		return err
	}
	if err := os.Remove(w.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("toolguard: %w", err)
	}
	return nil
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
// one box's records; empty selects every box's, and those of runs outside
// a box. A record that shows no change is left alone, so a run in flight
// keeps its watch. A fork's record is taken again, so it goes on watching
// from what is there now; any other run's is removed.
func (g *Guard) Ack(_ context.Context, repoDir string) ([]Acked, error) {
	want := ""
	if repoDir != "" {
		abs, err := filepath.Abs(repoDir)
		if err != nil {
			return nil, fmt.Errorf("toolguard: %w", err)
		}
		want = abs
	}
	paths, err := g.records(true)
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
		changes, _, err := rec.changed()
		if err != nil {
			return out, err
		}
		if len(changes) == 0 {
			continue
		}
		if err := settle(rec, path); err != nil {
			return out, err
		}
		out = append(out, Acked{Repo: rec.Repo, Changed: pathsOf(changes)})
	}
	return out, nil
}

func settle(rec record, path string) error {
	if !rec.Lasting {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("toolguard: %w", err)
		}
		return nil
	}
	fresh, err := snapshot(rec.Repo, true, rec.Local, rec.Dirs, rec.Tools)
	if err != nil {
		return err
	}
	fresh.Finished = fresh.Started
	return fresh.write(path)
}

func snapshot(repo string, lasting, local bool, dirs, tools []string) (record, error) {
	rec := record{
		Repo: repo, Started: time.Now().UTC(), Lasting: lasting, Local: local,
		Dirs: dirs, Tools: tools, Files: map[string]fingerprint{},
	}
	for _, dir := range dirs {
		entries, err := entries(dir)
		if err != nil {
			return record{}, err
		}
		for _, path := range entries {
			if err := rec.add(path); err != nil {
				return record{}, err
			}
		}
	}
	for _, tool := range tools {
		if err := rec.add(tool); err != nil {
			return record{}, err
		}
	}
	return rec, nil
}

func (r record) add(path string) error {
	fp, ok, err := fingerprintOf(path)
	if err != nil {
		return err
	}
	if ok {
		r.Files[path] = fp
	}
	return nil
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

// changed lists what exists now and either was not there when the record
// was taken or is not the file it was, sorted, and apart from those the
// links that were re-created pointing at the same, untouched file.
// Something that disappeared is not listed: a missing entry cannot be
// executed, and the lookup falls through to a later directory that is
// watched too or that the box user cannot write.
func (r record) changed() ([]change, []string, error) {
	candidates := map[string]bool{}
	for path := range r.Files {
		candidates[path] = true
	}
	for _, dir := range r.Dirs {
		entries, err := entries(dir)
		if err != nil {
			return nil, nil, err
		}
		for _, path := range entries {
			candidates[path] = true
		}
	}
	var out []change
	var relinks []string
	for path := range candidates {
		now, ok, err := fingerprintOf(path)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		was, known := r.Files[path]
		switch {
		case !known:
			out = append(out, change{path: path, at: now.changedAt()})
		case compare(was, now) == relinked:
			relinks = append(relinks, path)
		case compare(was, now) == changedFile:
			out = append(out, change{path: path, at: now.changedAt()})
		}
	}
	slices.SortFunc(out, func(a, b change) int { return strings.Compare(a.path, b.path) })
	slices.Sort(relinks)
	return out, relinks, nil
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

// records are the record files Verify reads (every box's, and those kept
// to this guard's own directory), or with all, every record on the host.
func (g *Guard) records(all bool) ([]string, error) {
	dir, err := g.stateDir()
	if err != nil {
		return nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	pattern := ""
	switch {
	case all:
		pattern = filepath.Join(dir, localDir, "*.json")
	case g.Local != "":
		own, err := filepath.Abs(g.Local)
		if err != nil {
			return nil, fmt.Errorf("toolguard: %w", err)
		}
		pattern = filepath.Join(dir, localDir, name(own)+"*.json")
	default:
		return paths, nil
	}
	local, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	return append(paths, local...), nil
}

// localDir holds the records of runs outside every box, which Verify reads
// only for a guard of the same directory.
const localDir = "local"

// recordPath is a box's record: one for its last fork run, which lasts, and
// one for the run without secrets in flight, so a same-repo run's clean
// finish never clears the fork's baseline. A run outside every box keeps
// its records in localDir.
func (g *Guard) recordPath(abs string, untrustedHead, local bool) (string, error) {
	dir, err := g.stateDir()
	if err != nil {
		return "", err
	}
	if local {
		dir = filepath.Join(dir, localDir)
	}
	n := name(abs)
	if !untrustedHead {
		n += "-run"
	}
	return filepath.Join(dir, n+".json"), nil
}

// name is a directory's record name.
func name(abs string) string {
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:8])
}

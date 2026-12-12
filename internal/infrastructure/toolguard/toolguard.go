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
}

type record struct {
	Repo    string    `json:"repo"`
	Started time.Time `json:"started"`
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
	path, err := g.recordPath(repoDir, untrustedHead)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	var tools []string
	for _, tool := range g.Tools {
		if filepath.IsAbs(tool) && userWritable(tool) {
			tools = append(tools, tool)
		}
	}
	rec, err := snapshot(abs, untrustedHead, g.dirs(), tools)
	if err != nil {
		return nil, err
	}
	if err := rec.write(path); err != nil {
		return nil, err
	}
	return &watch{rec: rec, path: path}, nil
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
// user's, so one box's fork reaches every other box's trusted runs.
func (g *Guard) Verify(context.Context) error {
	paths, err := g.records()
	if err != nil {
		return err
	}
	for _, path := range paths {
		rec, err := load(path)
		if err != nil {
			return err
		}
		changed, err := rec.changed()
		if err != nil {
			return err
		}
		if len(changed) > 0 {
			return refusal(rec, path, changed)
		}
	}
	return nil
}

func refusal(rec record, path string, changed []string) error {
	return fmt.Errorf("%w: %s, in a directory the box user can write, is new or different since "+
		"the untrusted run of %s started at %s, and a trusted run would execute it with its secrets. "+
		"If you put it there yourself (brew upgrade, go install, cargo install), accept it with "+
		"`kiln box ack-tools --dir %s` (or --all, after an upgrade every box sees). "+
		"Otherwise treat the box as compromised: remove it and rotate the credentials the box holds, then acknowledge. "+
		"A box PATH without user-writable directories (it is captured by kiln box install) avoids this (record %s)",
		ports.ErrToolTampered, strings.Join(changed, ", "), rec.Repo, rec.Started.Format(time.RFC3339), rec.Repo, path)
}

type watch struct {
	rec  record
	path string
}

// Finish implements ports.ToolWatch. A fork's record stays: it is the
// baseline every trusted run is checked against until the next fork run.
// Any other run's goes once it finished clean; one that planted keeps it,
// so trusted runs refuse until the operator acknowledges.
func (w *watch) Finish() ([]string, error) {
	changed, err := w.rec.changed()
	if err != nil {
		return nil, err
	}
	if len(changed) > 0 {
		return changed, nil
	}
	if !w.rec.Lasting {
		if err := os.Remove(w.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("toolguard: %w", err)
		}
	}
	return nil, nil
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
// one box's records; empty selects every box's. A record that shows no
// change is left alone, so a run in flight keeps its watch. A fork's
// record is taken again, so it goes on watching from what is there now;
// any other run's is removed.
func (g *Guard) Ack(_ context.Context, repoDir string) ([]Acked, error) {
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
		changed, err := rec.changed()
		if err != nil {
			return out, err
		}
		if len(changed) == 0 {
			continue
		}
		if err := settle(rec, path); err != nil {
			return out, err
		}
		out = append(out, Acked{Repo: rec.Repo, Changed: changed})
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
	fresh, err := snapshot(rec.Repo, true, rec.Dirs, rec.Tools)
	if err != nil {
		return err
	}
	return fresh.write(path)
}

func snapshot(repo string, lasting bool, dirs, tools []string) (record, error) {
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

// changed lists what exists now and either was not there when the record
// was taken or is not the file it was, sorted. Something that disappeared
// is not listed: a missing entry cannot be executed, and the lookup falls
// through to a later directory that is watched too or that the box user
// cannot write.
func (r record) changed() ([]string, error) {
	candidates := map[string]bool{}
	for path := range r.Files {
		candidates[path] = true
	}
	for _, dir := range r.Dirs {
		entries, err := entries(dir)
		if err != nil {
			return nil, err
		}
		for _, path := range entries {
			candidates[path] = true
		}
	}
	var out []string
	for path := range candidates {
		now, ok, err := fingerprintOf(path)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if was, known := r.Files[path]; !known || was != now {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out, nil
}

func fingerprintOf(path string) (fingerprint, bool, error) {
	self, ok, err := lstat(path)
	if err != nil || !ok {
		return fingerprint{}, ok, toolErr(err)
	}
	fp := fingerprint{Self: self}
	if info, err := os.Lstat(path); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return fp, true, nil
	}
	if target, err := filepath.EvalSymlinks(path); err == nil {
		// A dangling link is recorded as itself; following one that
		// resolves records the file a lookup would execute.
		if t, ok, err := lstat(target); err == nil && ok {
			fp.Target = t
		}
	}
	return fp, true, nil
}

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
// finish never clears the fork's baseline.
func (g *Guard) recordPath(repoDir string, untrustedHead bool) (string, error) {
	dir, err := g.stateDir()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return "", fmt.Errorf("toolguard: %w", err)
	}
	sum := sha256.Sum256([]byte(abs))
	name := hex.EncodeToString(sum[:8])
	if !untrustedHead {
		name += "-run"
	}
	return filepath.Join(dir, name+".json"), nil
}

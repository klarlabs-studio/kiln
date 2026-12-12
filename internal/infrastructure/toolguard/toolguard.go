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
// The record stays after the untrusted run finishes. A process the gate
// left behind, or a login item it installed, can plant later; only a
// baseline that outlives the run sees that. The cost is that an operator's
// own `brew upgrade` after a fork run stops trusted runs until they say so,
// and the refusal tells them how.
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
	Repo    string                 `json:"repo"`
	Started time.Time              `json:"started"`
	Dirs    []string               `json:"dirs"`
	Files   map[string]fingerprint `json:"files"`
}

// Watch implements ports.ToolGuard.
func (g *Guard) Watch(ctx context.Context, repoDir string) (ports.ToolWatch, error) {
	if err := g.Verify(ctx); err != nil {
		return nil, err
	}
	path, err := g.recordPath(repoDir)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	rec, err := g.snapshot(abs)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	return &watch{rec: rec}, nil
}

// Verify implements ports.ToolGuard.
//
// Every box's record is read, not only this one's: the directories are the
// user's, so one box's fork reaches every other box's trusted runs.
func (g *Guard) Verify(context.Context) error {
	dir, err := g.stateDir()
	if err != nil {
		return err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return fmt.Errorf("toolguard: %w", err)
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
		"If you put it there yourself (brew upgrade, go install, cargo install), delete %s to accept it. "+
		"Otherwise treat the box as compromised: remove it, rotate the credentials the box holds, then delete %s. "+
		"A box PATH without user-writable directories (it is captured by kiln box install) avoids this",
		ports.ErrToolTampered, strings.Join(changed, ", "), rec.Repo, rec.Started.Format(time.RFC3339), path, path)
}

type watch struct{ rec record }

// Finish implements ports.ToolWatch. The record stays: it is the baseline
// every trusted run is checked against until the next untrusted run.
func (w *watch) Finish() ([]string, error) {
	changed, err := w.rec.changed()
	if err != nil || len(changed) == 0 {
		return nil, err
	}
	return changed, nil
}

func (g *Guard) snapshot(repo string) (record, error) {
	rec := record{Repo: repo, Started: time.Now().UTC(), Dirs: g.dirs(), Files: map[string]fingerprint{}}
	for _, dir := range rec.Dirs {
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
	for _, tool := range g.Tools {
		if filepath.IsAbs(tool) && userWritable(tool) {
			if err := rec.add(tool); err != nil {
				return record{}, err
			}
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

func (g *Guard) recordPath(repoDir string) (string, error) {
	dir, err := g.stateDir()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return "", fmt.Errorf("toolguard: %w", err)
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".json"), nil
}

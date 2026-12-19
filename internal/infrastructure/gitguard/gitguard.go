// Package gitguard watches the git configuration an untrusted run could
// plant, restores it afterwards, and keeps a trusted run from starting on
// configuration a run it could not finish watching may have left (#141).
package gitguard

import (
	"bufio"
	"bytes"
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

	"go.klarlabs.de/kiln/internal/application/ports"
)

// Guard implements ports.GitGuard.
type Guard struct {
	// StateDir holds one pending record per repository while an untrusted
	// run is being watched: hashes only, never the files, which can hold
	// credentials. Empty means <user cache dir>/kiln/gitguard.
	StateDir string
}

// New builds a guard with the default state directory.
func New() *Guard { return &Guard{} }

// entry is one watched path as it was: its type from Lstat, never what a
// symlink points at (a dangling link is not absent), a symlink's target,
// and the hash of the content git would read there.
type entry struct {
	Exists bool        `json:"exists"`
	Mode   fs.FileMode `json:"mode"`
	Link   string      `json:"link,omitempty"`
	// Vanishable marks a file of a worktree or submodule that existed when
	// the watch began: one removed with its worktree (another run's own
	// cleanup) is not a plant, and is not brought back.
	Vanishable bool   `json:"vanishable,omitempty"`
	Hash       string `json:"sha256,omitempty"`
	body       []byte
}

type snapshot map[string]entry

// Watch implements ports.GitGuard.
func (g *Guard) Watch(ctx context.Context, repoDir string) (ports.GitWatch, error) {
	if err := g.Clean(ctx, repoDir); err != nil {
		return nil, err
	}
	snap, err := take(watched(repoDir))
	if err != nil {
		return nil, err
	}
	record, err := g.record(repoDir)
	if err != nil {
		return nil, err
	}
	// Replaced whole, never rewritten in place: every box of the user reads
	// every record before a trusted run, and one caught half-written would
	// refuse that run (#263).
	if err := save(record, snap); err != nil {
		return nil, err
	}
	return &watch{snap: snap, record: record}, nil
}

// Clean implements ports.GitGuard.
//
// The records are the hashes taken when an untrusted run started, and they
// outlive the run: something it left behind can write after the guard
// restored (#237 review), so every trusted run compares against them, and
// they go only when the next untrusted run's watch replaces them.
//
// Besides this repository's own pending record, every other box's is read
// for the files boxes share: the user's global git configuration. With
// KILN_MAX_PARALLEL above one, another box's fork may be running right now,
// and what it plants there reaches this trusted run as much as its own.
func (g *Guard) Clean(_ context.Context, repoDir string) error {
	own, err := g.record(repoDir)
	if err != nil {
		return err
	}
	records, err := filepath.Glob(filepath.Join(filepath.Dir(own), "*.json"))
	if err != nil {
		return err
	}
	shared := watched("")
	for _, record := range records {
		pending, err := g.pending(record)
		if err != nil {
			return err
		}
		if pending == nil {
			continue
		}
		if record != own {
			for path := range pending {
				if !slices.Contains(shared, path) {
					delete(pending, path)
				}
			}
		}
		changed, err := pending.changed()
		if err != nil {
			return err
		}
		switch {
		case len(changed) > 0 && record == own:
			return fmt.Errorf("%w: since the last untrusted run started, %s changed: the run did not finish, "+
				"or something it left behind (a crontab or launchd job of the box user, a detached process or "+
				"container, #237) changed it afterwards. "+
				"Kiln kept no copy to restore from. Review them (git config --list --show-origin, "+
				"and any filter, credential, sshCommand or include entries), then delete %s to let trusted runs start",
				ports.ErrGitTampered, strings.Join(changed, ", "), record)
		case len(changed) > 0:
			// The record outlives that box's run: a change found now may
			// never be restored, and the message cannot promise it will.
			return fmt.Errorf("%w: %s, which every box of this user reads, changed since another box's "+
				"untrusted run began watching it (record %s). If that run is still going, it restores what it "+
				"changed when it finishes, and the next trusted run here starts. If it has finished, nothing "+
				"restores it: something the run left behind (#237) or someone else changed it afterwards. "+
				"Review it (git config --list --show-origin, and any filter, credential, sshCommand or include "+
				"entries), then delete the record to let trusted runs start",
				ports.ErrGitTampered, strings.Join(changed, ", "), record)
		}
		// An unchanged record stays: it is the baseline every later
		// trusted run is checked against, until the next untrusted run's
		// watch replaces it (#237 review).
	}
	return nil
}

// Rewrite runs write, kiln's own change to the clone's .git/config (a box
// install moving its remote to HTTPS), and moves this repository's baseline
// to what it wrote, so trusted runs keep starting (#237 review). Only that
// file's entry moves, and only after the baseline still held for every file
// the record watches: kiln writes nothing over a change it did not make,
// which keeps stopping trusted runs. A write that fails halfway is kiln's
// all the same, and its error is returned as it is.
func (g *Guard) Rewrite(_ context.Context, repoDir string, write func() error) error {
	own, err := g.record(repoDir)
	if err != nil {
		return err
	}
	pending, err := load(own)
	if errors.Is(err, fs.ErrNotExist) {
		return write()
	}
	if err != nil {
		return err
	}
	changed, err := pending.changed()
	if err != nil {
		return err
	}
	if len(changed) > 0 {
		return fmt.Errorf("%w: kiln will not change %s: since the last untrusted run started, %s changed, "+
			"and trusted runs stay stopped. Review them (git config --list --show-origin), "+
			"then delete %s and try again", ports.ErrGitTampered, repoDir, strings.Join(changed, ", "), own)
	}
	wrote := write()
	config := filepath.Join(repoDir, ".git", "config")
	was, watched := pending[config]
	if !watched {
		return wrote
	}
	now, err := read(config)
	if err != nil {
		return errors.Join(wrote, err)
	}
	now.Vanishable = was.Vanishable
	pending[config] = now
	if err := save(own, pending); err != nil {
		return errors.Join(wrote, err)
	}
	return wrote
}

// save replaces record with snap, never half-written.
func save(record string, snap snapshot) error {
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		return fmt.Errorf("gitguard: %w", err)
	}
	if err := replaceFile(record, raw, 0o600); err != nil {
		return fmt.Errorf("gitguard: %w", err)
	}
	return nil
}

// pending is the record at path, or nil when it is gone: another box's
// listing can name a record its operator deletes before it is read (#263).
func (g *Guard) pending(record string) (snapshot, error) {
	s, err := load(record)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return s, err
}

func load(record string) (snapshot, error) {
	raw, err := os.ReadFile(record) //nolint:gosec // kiln's own state file
	if err != nil {
		return nil, fmt.Errorf("gitguard: %w", err)
	}
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("gitguard: %s: %w", record, err)
	}
	return s, nil
}

type watch struct {
	snap   snapshot
	record string
}

// Finish implements ports.GitWatch.
func (w *watch) Finish() ([]string, error) {
	changed, err := w.snap.changed()
	if err != nil {
		return nil, err
	}
	// Every path is restored that can be; the record stays when any could
	// not, so trusted runs refuse until the operator looks.
	var failed []error
	for _, path := range changed {
		if err := w.snap[path].restore(path); err != nil {
			failed = append(failed, fmt.Errorf("gitguard: restore %s: %w", path, err))
		}
	}
	if len(failed) > 0 {
		return changed, errors.Join(failed...)
	}
	// The record stays as the baseline: what was restored is what it
	// hashes, and a later change (a deferred job the run scheduled) stops
	// the next trusted run (#237 review).
	return changed, nil
}

// restore puts path back as it was, never through a symlink and never
// half-written: the old state is built beside it and renamed over it.
//
// A watched symlink whose target's content changed is not restored: that
// would write through the link into a file the operator keeps elsewhere.
// The caller reports it, and the pending record stops trusted runs.
func (e entry) restore(path string) error {
	now, err := read(path)
	if err != nil {
		return err
	}
	if !e.Exists {
		return removeAny(path)
	}
	switch {
	case e.Mode.Type() == fs.ModeSymlink:
		if now.Mode.Type() == fs.ModeSymlink && now.Link == e.Link {
			return fmt.Errorf("the file %s links to (%s) changed; kiln does not write through a link, review and restore it",
				path, e.Link)
		}
		return replaceLink(path, e.Link)
	case e.Mode.IsRegular():
		return replaceFile(path, e.body, e.Mode.Perm())
	default:
		return fmt.Errorf("%s was a %s, which kiln does not restore", path, e.Mode.Type())
	}
}

// removeAny removes whatever stands at path, a planted directory included.
func removeAny(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.IsDir():
		return os.RemoveAll(path)
	}
	return os.Remove(path)
}

// beforeFill runs once the temporary file exists and before its content is
// written: the window a writer of the directory has to swap it (tests).
var beforeFill = func(string) {}

// replaceFile puts body at path with perm, never half-written and never
// through a link (#266). The content goes through the handle of a temporary
// file created beside path (O_EXCL), is synced, and the file is renamed over
// path, which a rename replaces without following. Writing the temporary
// name again would follow a link planted there in the meantime by anything
// that can write the directory: a clone's .git, which an untrusted run
// wrote, or the records' directory.
func replaceFile(path string, body []byte, perm fs.FileMode) error {
	tmp, f, err := temp(path)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	beforeFill(tmp)
	made, err := fill(f, body, perm)
	if err != nil {
		return err
	}
	return swapIn(tmp, path, made)
}

// fill writes body through f, sets its mode, syncs it and closes it, and
// returns what it wrote: the file the rename must put in place.
func fill(f *os.File, body []byte, perm fs.FileMode) (os.FileInfo, error) {
	_, err := f.Write(body)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	var made os.FileInfo
	if err == nil {
		made, err = f.Stat()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return made, err
}

// replaceLink puts a symlink to target at path. os.Symlink does not follow
// and fails on a name that exists, so a name is safe here.
func replaceLink(path, target string) error {
	tmp, f, err := temp(path)
	if err != nil {
		return err
	}
	_ = f.Close()
	_ = os.Remove(tmp)
	defer func() { _ = os.Remove(tmp) }()
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	made, err := os.Lstat(tmp)
	if err != nil {
		return err
	}
	return swapIn(tmp, path, made)
}

// temp creates an empty temporary sibling of path, exclusively.
func temp(path string) (string, *os.File, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".kiln-restore-*")
	if err != nil {
		return "", nil, err
	}
	return f.Name(), f, nil
}

// swapIn renames tmp over path and checks that what now stands at path is
// made, the file kiln wrote: one swapped in under the temporary name before
// the rename is not taken for kiln's.
func swapIn(tmp, path string, made os.FileInfo) error {
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	now, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(made, now) {
		return fmt.Errorf("%s was swapped while kiln wrote it (a %s stands there, not kiln's file): "+
			"something else writes that directory", path, typeName(now.Mode()))
	}
	return nil
}

func typeName(m fs.FileMode) string {
	switch {
	case m.IsRegular():
		return "file"
	case m.Type() == fs.ModeSymlink:
		return "symlink"
	case m.IsDir():
		return "directory"
	}
	return m.Type().String()
}

// changed lists the watched paths whose state is not what was recorded,
// sorted. A file that appears or disappears counts.
func (s snapshot) changed() ([]string, error) {
	var out []string
	for path, was := range s {
		now, err := read(path)
		if err != nil {
			return nil, err
		}
		if was.Vanishable && !now.Exists {
			continue
		}
		if now.Exists != was.Exists || now.Mode.Type() != was.Mode.Type() || now.Link != was.Link || now.Hash != was.Hash {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out, nil
}

func take(paths []string) (snapshot, error) {
	snap := snapshot{}
	for len(paths) > 0 {
		path := paths[0]
		paths = paths[1:]
		if _, seen := snap[path]; seen {
			continue
		}
		e, err := read(path)
		if err != nil {
			return nil, err
		}
		// One that is absent now and appears later is a plant all the same.
		e.Vanishable = e.Exists && vanishable(path)
		snap[path] = e
		// A planted include would be restored with the file that names
		// it; one the operator wrote is watched like the file itself.
		paths = append(paths, includes(path, e.body)...)
	}
	return snap, nil
}

func read(path string) (entry, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return entry{}, nil
	}
	if err != nil {
		return entry{}, fmt.Errorf("gitguard: %w", err)
	}
	e := entry{Exists: true, Mode: info.Mode()}
	switch {
	case info.Mode().Type() == fs.ModeSymlink:
		if e.Link, err = os.Readlink(path); err != nil {
			return entry{}, fmt.Errorf("gitguard: %w", err)
		}
	case !info.Mode().IsRegular():
		// A directory, fifo or device where git reads a file: recorded by
		// its type, so it differs from anything else.
		return e, nil
	}
	// What git reads there: a symlink's target, whose content can change
	// without the link changing.
	body, err := os.ReadFile(path) //nolint:gosec // a git config file kiln watches
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return entry{}, fmt.Errorf("gitguard: %w", err)
	}
	sum := sha256.Sum256(body)
	e.Hash, e.body = hex.EncodeToString(sum[:]), body
	return e, nil
}

// watched are the files whose configuration a trusted run's git reads
// besides the system's, which the box user cannot write, and the files that
// point git at another repository's configuration, objects or history.
//
// An empty repoDir returns only the user's global files, which every box
// on the machine shares.
func watched(repoDir string) []string {
	var paths []string
	if repoDir != "" {
		gitDir := filepath.Join(repoDir, ".git")
		paths = append(paths,
			filepath.Join(gitDir, "config"),
			filepath.Join(gitDir, "config.worktree"),
			filepath.Join(gitDir, "info", "attributes"),
			// Grafts give a commit other parents (#228). Every git kiln
			// starts ignores them (GIT_GRAFT_FILE); one an untrusted run
			// writes is still tampering, and is undone.
			filepath.Join(gitDir, "info", "grafts"),
			// commondir points git at another directory for the config,
			// refs and objects: a planted one hands every later git in the
			// clone a configuration this guard never saw, filters and
			// credential helpers included (#220).
			filepath.Join(gitDir, "commondir"),
			// alternates lends the clone another directory's objects, and
			// shallow cuts a commit's history off. Neither is ever written
			// but by a fetch or a clone, which no untrusted run does.
			filepath.Join(gitDir, "objects", "info", "alternates"),
			filepath.Join(gitDir, "shallow"))
		paths = append(paths, linked(gitDir)...)
	}
	if global := os.Getenv("GIT_CONFIG_GLOBAL"); global != "" {
		paths = append(paths, global)
	}
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".gitconfig"))
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		}
	}
	if xdg != "" {
		paths = append(paths, filepath.Join(xdg, "git", "config"), filepath.Join(xdg, "git", "attributes"))
	}
	return paths
}

// includes are the paths a config file's include and includeIf sections
// name, resolved the way git resolves them: ~ to the home directory, a
// relative path against the including file's directory.
func includes(path string, body []byte) []string {
	var out []string
	inInclude := false
	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			section := strings.ToLower(strings.TrimLeft(line, "["))
			inInclude = strings.HasPrefix(section, "include")
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inInclude || !ok || !strings.EqualFold(strings.TrimSpace(key), "path") {
			continue
		}
		p := strings.Trim(strings.TrimSpace(value), `"`)
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			home, err := os.UserHomeDir()
			if err != nil {
				continue
			}
			p = filepath.Join(home, rest)
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(path), p)
		}
		out = append(out, filepath.Clean(p))
	}
	return out
}

// Paths are what the guard watches that no one clone holds: the user's
// global git configuration and the files its includes name, and the
// directory of the records (#262: a container that can write one of them
// keeps trusted runs out).
func (g *Guard) Paths() []string {
	paths := watched("")
	if record, err := g.record(string(filepath.Separator)); err == nil {
		paths = append(paths, filepath.Dir(record))
	}
	return paths
}

func (g *Guard) record(repoDir string) (string, error) {
	dir := g.StateDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("gitguard: %w", err)
		}
		dir = filepath.Join(base, "kiln", "gitguard")
	}
	// Relative, the records would follow the working directory: a clone an
	// untrusted run writes, or a different directory for every command
	// (#266). Refused, so no watch starts and no trusted run either.
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("gitguard: the state directory %q is not absolute", dir)
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".json"), nil
}

// linked are the files of the worktrees and submodules the clone has now
// that git reads as configuration or as a pointer to another directory:
// each worktree's commondir, gitdir and config.worktree, and each
// submodule's config (re-review of #235). Those created later are the
// run's own worktree or another run's, which a trusted run never uses.
func linked(gitDir string) []string {
	var out []string
	worktrees, _ := filepath.Glob(filepath.Join(gitDir, "worktrees", "*"))
	for _, w := range worktrees {
		if info, err := os.Lstat(w); err != nil || !info.IsDir() {
			continue
		}
		out = append(out,
			filepath.Join(w, "commondir"), filepath.Join(w, "gitdir"), filepath.Join(w, "config.worktree"))
	}
	modules, _ := filepath.Glob(filepath.Join(gitDir, "modules", "*", "config"))
	return append(out, modules...)
}

// vanishable reports whether path is one of linked's: a file that goes
// away with its worktree.
func vanishable(path string) bool {
	sep := string(filepath.Separator)
	return strings.Contains(path, sep+".git"+sep+"worktrees"+sep) || strings.Contains(path, sep+".git"+sep+"modules"+sep)
}

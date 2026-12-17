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

type entry struct {
	Exists bool        `json:"exists"`
	Mode   fs.FileMode `json:"mode"`
	Hash   string      `json:"sha256,omitempty"`
	body   []byte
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
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		return nil, fmt.Errorf("gitguard: %w", err)
	}
	if err := os.WriteFile(record, raw, 0o600); err != nil {
		return nil, fmt.Errorf("gitguard: %w", err)
	}
	return &watch{snap: snap, record: record}, nil
}

// Clean implements ports.GitGuard.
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
		pending, err := load(record)
		if err != nil {
			return err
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
			return fmt.Errorf("%w: an untrusted run did not finish, and since it started %s changed. "+
				"Kiln kept no copy to restore from. Review them (git config --list --show-origin, "+
				"and any filter, credential, sshCommand or include entries), then delete %s to let trusted runs start",
				ports.ErrGitTampered, strings.Join(changed, ", "), record)
		case len(changed) > 0:
			return fmt.Errorf("%w: another box's untrusted run is watching %s, which has changed; "+
				"this trusted run waits for it to finish and restore (pending record %s)",
				ports.ErrGitTampered, strings.Join(changed, ", "), record)
		case record == own:
			if err := os.Remove(record); err != nil {
				return fmt.Errorf("gitguard: %w", err)
			}
		}
	}
	return nil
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
	for _, path := range changed {
		if err := w.snap[path].restore(path); err != nil {
			return changed, fmt.Errorf("gitguard: restore %s: %w", path, err)
		}
	}
	if err := os.Remove(w.record); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return changed, fmt.Errorf("gitguard: %w", err)
	}
	return changed, nil
}

func (e entry) restore(path string) error {
	if !e.Exists {
		err := os.Remove(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, e.body, e.Mode.Perm())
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
		if now.Exists != was.Exists || now.Hash != was.Hash {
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
		snap[path] = e
		// A planted include would be restored with the file that names
		// it; one the operator wrote is watched like the file itself.
		paths = append(paths, includes(path, e.body)...)
	}
	return snap, nil
}

func read(path string) (entry, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return entry{}, nil
	}
	if err != nil {
		return entry{}, fmt.Errorf("gitguard: %w", err)
	}
	if info.IsDir() {
		return entry{}, fmt.Errorf("gitguard: %s is a directory", path)
	}
	body, err := os.ReadFile(path) //nolint:gosec // a git config file kiln watches
	if err != nil {
		return entry{}, fmt.Errorf("gitguard: %w", err)
	}
	sum := sha256.Sum256(body)
	return entry{Exists: true, Mode: info.Mode(), Hash: hex.EncodeToString(sum[:]), body: body}, nil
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

func (g *Guard) record(repoDir string) (string, error) {
	dir := g.StateDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("gitguard: %w", err)
		}
		dir = filepath.Join(base, "kiln", "gitguard")
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".json"), nil
}

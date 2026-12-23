package worktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Filters are the filter drivers a checkout may run (#238): none, unless
// the operator allows Git LFS (KILN_GIT_FILTERS=lfs).
type Filters struct {
	// LFS is the absolute path of the git-lfs kiln pinned at boot, or empty
	// for none: an LFS path is then checked out as its pointer file.
	LFS string
	// RemoteURL is the operator's pinned remote (#220), which git-lfs asks
	// for the objects. Empty leaves git-lfs only its local store.
	RemoteURL string
	// Log is told when a checkout builds LFS pointers. Nil says nothing.
	Log Warner
}

// Warner is the part of a logger a checkout uses.
type Warner interface {
	Warn(msg string, kv ...any)
}

// checkout writes sha's files into target, a worktree `git worktree add
// --no-checkout` made, and fills its index.
//
// A filter driver (filter.<name>.smudge or .process) runs a command for every
// path whose attributes name it, and the names and commands come from the
// clone's configuration, its info/attributes and the user's global config: all
// of them the untrusted runs can write, and a process one left behind can
// write after the git guard finished (#237). Naming the drivers to switch off
// cannot work, as any name can be written after it was read. So the files are
// written (read-tree) by a git that reads none of that configuration: a git
// directory of kiln's own, private to this checkout, with no global or system
// configuration. Only the commit's own .gitattributes apply, and only the
// drivers kiln writes into that directory's configuration run: none, or the
// pinned git-lfs.
//
// The two gits that read the clone's objects for that directory (rev-list
// and pack-objects, in verifiedObjects) do read the clone's own
// configuration: they run with --git-dir on it. Neither runs a filter, and
// hooks, fsmonitor, replace refs, grafts and the caches are off for every
// git kiln starts (execx). Lazy fetching is off too (GIT_NO_LAZY_FETCH): a
// run can make the clone a partial clone whose promisor remote runs a
// command of its choosing, and delete an object the checkout needs.
//
// Its objects are not the clone's either (#241). git does not check an
// object's hash when it reads one, and an untrusted run can write the
// clone's objects: a loose file, or a pack whose .idx points an id at
// another object, would be checked out as the commit's. So the private
// directory gets a store of its own, holding exactly the commit's objects,
// whose index git's index-pack computes from the bytes (verifiedObjects).
// A substituted object comes out under another id, the commit's own is
// missing, and the checkout fails rather than build it.
func checkout(ctx context.Context, r execx.Runner, outer, target, sha string, filters Filters) (gitDirs, error) {
	res, err := r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"rev-parse", "--path-format=absolute", "--git-common-dir", "--git-dir", "--git-path", "index", "--show-object-format"},
		Dir:  target,
	})
	if err != nil {
		return gitDirs{}, err
	}
	// One path per line: a path may hold spaces.
	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	if len(lines) != 4 {
		return gitDirs{}, fmt.Errorf("unexpected rev-parse output %q", res.Stdout)
	}
	common, gitDir, index, format := lines[0], lines[1], lines[2], lines[3]
	git, err := registered(common, gitDir)
	if err != nil {
		return gitDirs{}, err
	}
	return git, populate(ctx, r, outer, target, sha, filters, common, index, format)
}

// gitDirs are a registered worktree's git directories (Tree.GitCommon,
// Tree.GitPrivate).
type gitDirs struct{ common, private string }

// registered checks what git said of a worktree it has just added: its own
// directory is one of the common directory's worktrees.
func registered(common, gitDir string) (gitDirs, error) {
	common, private := filepath.Clean(common), filepath.Clean(gitDir)
	if !filepath.IsAbs(common) || filepath.Dir(private) != filepath.Join(common, "worktrees") {
		return gitDirs{}, fmt.Errorf("unexpected git directories %q, %q", common, gitDir)
	}
	return gitDirs{common: common, private: private}, nil
}

// populate writes sha's files into target (checkout).
func populate(ctx context.Context, r execx.Runner, outer, target, sha string, filters Filters, common, index, format string) error {

	scratch := filepath.Join(outer, "checkout.git")
	defer func() { _ = os.RemoveAll(scratch) }()
	env := checkoutEnv(index)
	if _, err := r.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"init", "--bare", "--quiet", "--template=", "--object-format=" + format, scratch},
		Dir: outer, Env: env,
	}); err != nil {
		return err
	}
	if err := verifiedObjects(ctx, r, common, scratch, outer, sha, env); err != nil {
		return fmt.Errorf("copy %s's objects into a verified store: %w", sha, err)
	}
	for _, kv := range filters.config() {
		if _, err := r.Run(ctx, execx.Cmd{
			Name: "git", Args: []string{"config", "--file", filepath.Join(scratch, "config"), kv[0], kv[1]},
			Dir: outer, Env: env,
		}); err != nil {
			return err
		}
	}
	if _, err := r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"--git-dir=" + scratch, "--work-tree=" + target, "read-tree", "--reset", "-u", sha},
		Dir:  target, Env: env,
	}); err != nil {
		return err
	}
	if filters.LFS == "" && filters.Log != nil && NamesLFS(ctx, r, target, sha, env, "--git-dir="+scratch) {
		filters.Log.Warn("this commit stores files in Git LFS, and they were checked out as pointer files: "+
			"the build sees the pointers, not the objects; set KILN_GIT_FILTERS=lfs if it needs them", "commit", sha)
	}
	return nil
}

// NamesLFS reports whether a .gitattributes file in rev's tree names the
// lfs filter. It reads blobs only: no attribute, driver or textconv runs.
// gitArgs come before the command (a --git-dir); env nil inherits.
func NamesLFS(ctx context.Context, r execx.Runner, dir, rev string, env []string, gitArgs ...string) bool {
	args := append(append([]string{}, gitArgs...), "grep", "-q", "-I", "-e", "filter=lfs", rev, "--",
		".gitattributes", ":(glob)**/.gitattributes")
	_, err := r.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir, Env: env})
	return err == nil
}

// config is what the checkout's git directory is configured with. No
// attributes file of the user's ($XDG_CONFIG_HOME/git/attributes, which no
// GIT_CONFIG_* setting turns off): only the commit's own .gitattributes say
// how its bytes are written.
func (f Filters) config() [][2]string {
	kv := [][2]string{{"core.attributesFile", os.DevNull}}
	if f.LFS == "" {
		return kv
	}
	// The long-running process: one git-lfs for the checkout, not one per
	// object. Required, so an object git-lfs cannot fetch fails the
	// checkout rather than building a pointer.
	kv = append(kv,
		[2]string{"filter.lfs.process", shellQuote(f.LFS) + " filter-process"},
		[2]string{"filter.lfs.required", "true"},
	)
	if f.RemoteURL != "" {
		kv = append(kv, [2]string{"remote.origin.url", f.RemoteURL})
	}
	return kv
}

// checkoutEnv is the environment of the checkout's git: the parent's, with
// no git location or configuration of its own, no global or system
// configuration, no prompt, no lazy fetch of a missing object from a
// promisor remote, and the worktree's index.
func checkoutEnv(index string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_INDEX_FILE="+index,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
	)
}

// shellQuote quotes s for the shell git runs a driver command with.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// verifiedObjects fills scratch's object store with exactly sha's objects
// (the commit and everything in its tree) read from the clone at common,
// through a pack whose index index-pack computes from the bytes: every id in
// scratch is the hash of what it names, whatever the clone's files said.
//
// rev-list and pack-objects read the clone with the environment the private
// directory uses (no global or system configuration) and kiln's hardening
// (no replace refs, grafts, commit-graph or multi-pack-index). The pack is
// written to a file of kiln's, never piped through this process, with no
// delta search: it lives for one checkout.
func verifiedObjects(ctx context.Context, r execx.Runner, common, scratch, outer, sha string, env []string) error {
	list, err := r.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"--git-dir=" + common, "rev-list", "--objects", "--no-walk", "--end-of-options", sha},
		Dir: outer, Env: env,
	})
	if err != nil {
		return err
	}
	staging := filepath.Join(outer, "pack")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if _, err := r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"--git-dir=" + common, "pack-objects", "-q", "--window=0", filepath.Join(staging, "objects")},
		Dir:  outer, Env: env,
		Stdin: strings.NewReader(list.Stdout),
	}); err != nil {
		return err
	}
	packs, err := filepath.Glob(filepath.Join(staging, "objects-*.pack"))
	if err != nil {
		return err
	}
	if len(packs) == 0 {
		return fmt.Errorf("pack-objects wrote no pack for %s", sha)
	}
	into := filepath.Join(scratch, "objects", "pack")
	if err := os.MkdirAll(into, 0o700); err != nil {
		return err
	}
	for i, pack := range packs {
		// pack-objects' own .idx was built from the clone's ids: never used.
		name := filepath.Join(into, fmt.Sprintf("pack-verified-%d", i))
		if err := os.Rename(pack, name+".pack"); err != nil {
			return err
		}
		if _, err := r.Run(ctx, execx.Cmd{
			Name: "git", Args: []string{"--git-dir=" + scratch, "index-pack", "-o", name + ".idx", name + ".pack"},
			Dir: outer, Env: env,
		}); err != nil {
			return err
		}
	}
	return nil
}

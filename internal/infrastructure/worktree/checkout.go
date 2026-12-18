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
// written by a git that reads none of that configuration: a git directory of
// kiln's own, private to this checkout, borrowing the clone's objects
// through alternates, with no global or system configuration. Only the
// commit's own .gitattributes apply, and only the drivers kiln writes into that
// directory's configuration run: none, or the pinned git-lfs.
func checkout(ctx context.Context, r execx.Runner, outer, target, sha string, filters Filters) error {
	res, err := r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"rev-parse", "--path-format=absolute", "--git-common-dir", "--git-path", "index", "--show-object-format"},
		Dir:  target,
	})
	if err != nil {
		return err
	}
	lines := strings.Fields(res.Stdout)
	if len(lines) != 3 {
		return fmt.Errorf("unexpected rev-parse output %q", res.Stdout)
	}
	common, index, format := lines[0], lines[1], lines[2]

	scratch := filepath.Join(outer, "checkout.git")
	defer func() { _ = os.RemoveAll(scratch) }()
	env := checkoutEnv(index)
	if _, err := r.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"init", "--bare", "--quiet", "--template=", "--object-format=" + format, scratch},
		Dir: outer, Env: env,
	}); err != nil {
		return err
	}
	alternates := filepath.Join(scratch, "objects", "info", "alternates")
	if err := os.MkdirAll(filepath.Dir(alternates), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(alternates, []byte(filepath.Join(common, "objects")+"\n"), 0o600); err != nil {
		return err
	}
	for _, kv := range filters.config() {
		if _, err := r.Run(ctx, execx.Cmd{
			Name: "git", Args: []string{"config", "--file", filepath.Join(scratch, "config"), kv[0], kv[1]},
			Dir: outer, Env: env,
		}); err != nil {
			return err
		}
	}
	_, err = r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"--git-dir=" + scratch, "--work-tree=" + target, "read-tree", "--reset", "-u", sha},
		Dir:  target, Env: env,
	})
	return err
}

// config is what the checkout's git directory is configured with.
func (f Filters) config() [][2]string {
	if f.LFS == "" {
		return nil
	}
	// Per path, not the long-running process protocol: a checkout is the
	// only thing this directory serves. Required, so an object git-lfs
	// cannot fetch fails the checkout rather than building a pointer.
	kv := [][2]string{
		{"filter.lfs.smudge", shellQuote(f.LFS) + " smudge -- %f"},
		{"filter.lfs.required", "true"},
	}
	if f.RemoteURL != "" {
		kv = append(kv, [2]string{"remote.origin.url", f.RemoteURL})
	}
	return kv
}

// checkoutEnv is the environment of the checkout's git: the parent's, with
// no git location or configuration of its own, no global or system
// configuration, no prompt, and the worktree's index.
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
	)
}

// shellQuote quotes s for the shell git runs a driver command with.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

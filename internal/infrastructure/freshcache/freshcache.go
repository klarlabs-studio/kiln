// Package freshcache gives a run that publishes its own empty dependency and
// build caches, and turns off the per-user tool configuration a cache's
// tools would otherwise read: Go's user env file and npm's user and global
// npmrc. Each tool then fetches what the build needs and checks it against
// the commit's lockfile (go.sum and the checksum database, Cargo.lock,
// package-lock's integrity), so what is published depends on the commit
// and the network, not on what an earlier run left on the machine.
//
// It is not isolation: whatever else the build reads from the box user's
// home or toolchains is unchanged.
package freshcache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// GoBuildFresh says whether a run's own set gives Go a fresh build cache
// too. On macOS, yes. On Linux a run with secrets keeps kiln's trusted Go
// build cache, which Landlock keeps runs without secrets from writing;
// making it fresh as well is the owner's choice (ADR 0019).
var GoBuildFresh = runtime.GOOS == "darwin"

// ForRun makes the set of a run that holds secrets or may publish
// (isolation.Policy.FreshCaches), under parent as New, with Go's build
// cache fresh as GoBuildFresh says.
func ForRun(parent string) (*Set, error) {
	s, err := New(parent)
	if err != nil {
		return nil, err
	}
	s.GoBuild = GoBuildFresh
	return s, nil
}

// Prefix begins the name of every set's directory, for the collector of
// sets a killed publish left behind (worktree.Reap).
const Prefix = "kiln-fresh-"

// Set is one run's caches, under Root.
type Set struct {
	Root string
	// GoBuild says whether Env gives Go a fresh build cache too (New sets
	// it). Off, the build cache the run inherited is kept.
	GoBuild bool
}

// The directories and files of a set, by the variable that names each.
var layout = []struct {
	name, path string
	file       bool
}{
	{"GOMODCACHE", "go-mod", false},
	{"GOCACHE", "go-build", false},
	{"CARGO_HOME", "cargo", false},
	{"npm_config_cache", "npm", false},
	{"npm_config_userconfig", "npmrc", true},
	{"npm_config_globalconfig", "npmrc-global", true},
}

// New makes a set in a new directory under parent (the system's temporary
// directory when empty), readable and writable by the box user alone.
func New(parent string) (*Set, error) {
	root, err := os.MkdirTemp(parent, Prefix)
	if err != nil {
		return nil, err
	}
	s := &Set{Root: root, GoBuild: true}
	for _, l := range layout {
		p := filepath.Join(root, l.path)
		if l.file {
			err = os.WriteFile(p, nil, 0o600)
		} else {
			err = os.Mkdir(p, 0o700)
		}
		if err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}
	return s, nil
}

// Env is env with the set's caches in place of any inherited ones, Go's
// user env file off, and npm's user and global config pointed at empty
// files. Values are replaced, not added: a tool reading the first match
// would otherwise keep the old one. npm reads its variables in any case.
//
// A nil env is the process's own, as it is to execx: the set comes on top
// of what the run inherits, never instead of it. Everything else passes
// through, so settings a release needs from a private registry or proxy
// come from the box's environment (GOPRIVATE, GOPROXY, GONOSUMDB, GOAUTH;
// CARGO_REGISTRIES_<NAME>_INDEX and _TOKEN, CARGO_REGISTRY_TOKEN;
// npm_config_registry, or the project's .npmrc with ${VAR} references).
func (s *Set) Env(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	drop := map[string]bool{"goenv": true}
	for _, l := range layout {
		if l.name != "GOCACHE" || s.GoBuild {
			drop[strings.ToLower(l.name)] = true
		}
	}
	out := make([]string, 0, len(env)+len(layout)+1)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if drop[strings.ToLower(name)] {
			continue
		}
		out = append(out, kv)
	}
	for _, l := range layout {
		if l.name != "GOCACHE" || s.GoBuild {
			out = append(out, l.name+"="+filepath.Join(s.Root, l.path))
		}
	}
	return append(out, "GOENV=off")
}

// Close removes the set (RemoveTree).
func (s *Set) Close() error { return RemoveTree(s.Root) }

// RemoveTree removes path and everything under it, a tree build steps wrote.
// Go writes its module cache read-only, so each directory is made writable
// on the way down first, without following a link: a link is removed
// itself, and what it points to is never made writable, entered or removed.
// A path that is itself a link is removed as the link.
func RemoveTree(path string) error {
	// WalkDir does not follow links, the root included: a link to a
	// directory is an entry, not a directory to enter.
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = writableDir(p)
		}
		return nil
	})
	// RemoveAll removes links as links, never what they point to.
	return os.RemoveAll(path)
}

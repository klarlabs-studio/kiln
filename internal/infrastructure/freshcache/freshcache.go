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
	"strings"
)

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
	root, err := os.MkdirTemp(parent, "kiln-fresh-")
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
func (s *Set) Env(env []string) []string {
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

// Close removes the set. Go writes its module cache read-only, so write
// permission is restored on the way down first.
func (s *Set) Close() error {
	_ = filepath.WalkDir(s.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // the set's own directory, removed next
		}
		return nil
	})
	return os.RemoveAll(s.Root)
}

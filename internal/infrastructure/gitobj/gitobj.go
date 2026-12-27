// Package gitobj reads a commit's files and history out of a clone with
// every object's id checked against its bytes (#241).
//
// git does not check an object's hash when it reads one, and an untrusted
// run can write the clone's .git/objects: a loose file, a pack whose .idx
// points an id at another object, or a commit-graph, multi-pack-index or
// replace ref naming another one. A plain `git show <sha>:<path>` then
// answers with content the commit never had. Here git only fetches bytes
// (`cat-file --batch`); kiln hashes each object it is given, as git would
// have to write it, and refuses any whose hash is not the id asked for. A
// commit's id, which kiln holds from the remote, so pins its tree, the tree
// each entry, and the file its content. git runs with kiln's hardening
// (execx): no hooks, replace refs, grafts, caches or lazy fetch.
package gitobj

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git's object ids, not a security primitive of kiln's choosing
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// ErrSubstituted is an object whose bytes do not hash to its id: something
// other than git wrote it, and nothing read through it is used.
var ErrSubstituted = errors.New("an object's content does not hash to its id")

// Store reads verified objects out of the repository at Dir.
type Store struct {
	Runner execx.Runner
	// Dir is a directory inside the repository (a clone or its worktree).
	Dir string
}

// object is one object, verified: its kind and its content.
type object struct {
	kind string
	body []byte
}

// File returns the content of path in commit's tree: found is false when the
// tree has no such path. Every object on the way is verified; a path that is
// not a regular file (a link, a submodule, a directory) is an error.
func (s Store) File(ctx context.Context, commit, path string) (body []byte, found bool, err error) {
	if err := checkID(commit); err != nil {
		return nil, false, err
	}
	c, err := s.one(ctx, commit, "commit")
	if err != nil {
		return nil, false, err
	}
	tree, _, err := parseCommit(c.body)
	if err != nil {
		return nil, false, fmt.Errorf("commit %s: %w", commit, err)
	}
	parts := strings.Split(path, "/")
	for i, name := range parts {
		t, err := s.one(ctx, tree, "tree")
		if err != nil {
			return nil, false, err
		}
		mode, id, ok, err := lookup(t.body, name, len(commit)/2)
		switch {
		case err != nil:
			return nil, false, fmt.Errorf("tree %s: %w", tree, err)
		case !ok:
			return nil, false, nil
		case i < len(parts)-1:
			if mode != modeTree {
				return nil, false, nil
			}
			tree = id
		case mode != "100644" && mode != "100755":
			return nil, false, fmt.Errorf("%s at %s is not a regular file (mode %s)", path, commit, mode)
		default:
			b, err := s.one(ctx, id, "blob")
			if err != nil {
				return nil, false, err
			}
			return b.body, true, nil
		}
	}
	return nil, false, nil
}

// Commit returns a verified commit's tree and parents, in order.
func (s Store) Commit(ctx context.Context, id string) (tree string, parents []string, err error) {
	if err := checkID(id); err != nil {
		return "", nil, err
	}
	c, err := s.one(ctx, id, "commit")
	if err != nil {
		return "", nil, err
	}
	tree, parents, err = parseCommit(c.body)
	if err != nil {
		return "", nil, fmt.Errorf("commit %s: %w", id, err)
	}
	return tree, parents, nil
}

// FirstParents returns tip and its first-parent line, at most limit
// commits, each verified: every commit's first parent, read from its own
// verified bytes, is the next one listed. git only proposes the line
// (`rev-list --first-parent`); a substituted commit, or a line git lied
// about, is an error.
func (s Store) FirstParents(ctx context.Context, tip string, limit int) ([]string, error) {
	if err := checkID(tip); err != nil {
		return nil, err
	}
	res, err := s.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", limit), "--end-of-options", tip, "--"},
		Dir: s.Dir,
	})
	if err != nil {
		return nil, err
	}
	line := strings.Fields(res.Stdout)
	if len(line) == 0 || line[0] != tip {
		return nil, fmt.Errorf("rev-list did not start the line at %s", tip)
	}
	commits, err := s.read(ctx, dedupe(line), "commit")
	if err != nil {
		return nil, err
	}
	for i, id := range line {
		_, parents, err := parseCommit(commits[id].body)
		if err != nil {
			return nil, fmt.Errorf("commit %s: %w", id, err)
		}
		switch {
		case i == len(line)-1:
			if len(line) < limit && len(parents) > 0 {
				return nil, fmt.Errorf("the line ends at %s, which has a parent", id)
			}
		case len(parents) == 0 || parents[0] != line[i+1]:
			return nil, fmt.Errorf("%s's first parent is not %s, as git listed", id, line[i+1])
		}
	}
	return line, nil
}

// EverHad reports whether path exists in the tree of head or of any commit
// in its history. The commits are the ones `rev-list --parents` names, each
// verified, and they must be closed under their verified parents: a history
// git cut short (a shallow clone) or lied about is an error. More than limit
// commits is an error too: the caller decides on doubt.
func (s Store) EverHad(ctx context.Context, head, path string, limit int) (bool, error) {
	history, err := s.history(ctx, head, limit)
	if err != nil {
		return false, err
	}
	trees := make([]string, 0, len(history))
	for _, c := range history {
		trees = append(trees, c.tree)
	}
	parts := strings.Split(path, "/")
	for i, name := range parts {
		objs, err := s.read(ctx, dedupe(trees), "tree")
		if err != nil {
			return false, err
		}
		var next []string
		for id, t := range objs {
			mode, entry, ok, err := lookup(t.body, name, len(head)/2)
			switch {
			case err != nil:
				return false, fmt.Errorf("tree %s: %w", id, err)
			case !ok:
			case i == len(parts)-1:
				return true, nil
			case mode == modeTree:
				next = append(next, entry)
			}
		}
		if len(next) == 0 {
			return false, nil
		}
		trees = next
	}
	return false, nil
}

const modeTree = "40000"

// one reads a single object of kind.
func (s Store) one(ctx context.Context, id, kind string) (object, error) {
	objs, err := s.read(ctx, []string{id}, kind)
	if err != nil {
		return object{}, err
	}
	return objs[id], nil
}

// read fetches ids in one `git cat-file --batch`, verifies each, and
// requires each to be of kind.
func (s Store) read(ctx context.Context, ids []string, kind string) (map[string]object, error) {
	out := make(map[string]object, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	for _, id := range ids {
		if err := checkID(id); err != nil {
			return nil, err
		}
	}
	res, err := s.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"cat-file", "--batch"}, Dir: s.Dir,
		Stdin: strings.NewReader(strings.Join(ids, "\n") + "\n"),
	})
	if err != nil {
		return nil, err
	}
	rest := []byte(res.Stdout)
	for _, id := range ids {
		header, after, ok := bytes.Cut(rest, []byte("\n"))
		if !ok {
			return nil, fmt.Errorf("cat-file gave no answer for %s", id)
		}
		fields := strings.Fields(string(header))
		if len(fields) == 2 && fields[1] == "missing" {
			return nil, fmt.Errorf("object %s is missing", id)
		}
		if len(fields) != 3 || fields[0] != id {
			return nil, fmt.Errorf("cat-file answered %q for %s", header, id)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size+1 > len(after) || after[size] != '\n' {
			return nil, fmt.Errorf("cat-file gave a malformed object for %s", id)
		}
		body := after[:size]
		if got := ObjectID(fields[1], body, len(id)); got != id {
			return nil, fmt.Errorf("%w: %s %s hashes to %s", ErrSubstituted, fields[1], id, got)
		}
		if fields[1] != kind {
			return nil, fmt.Errorf("object %s is a %s, not a %s", id, fields[1], kind)
		}
		out[id] = object{kind: fields[1], body: body}
		rest = after[size+1:]
	}
	return out, nil
}

// ObjectID is git's id of an object of kind with body, in the format whose
// hex ids are idLen long: the one place kiln computes it.
func ObjectID(kind string, body []byte, idLen int) string {
	var h hash.Hash
	if idLen == 64 {
		h = sha256.New()
	} else {
		// SHA-1 is the object format's, not a choice: an id computed any
		// other way would match nothing. What a substitution needs is a
		// second preimage of an id git already accepted (its own hashing
		// refuses collision-attack objects on fetch), which SHA-1 still
		// resists.
		// nox:ignore CRYPTO-001 -- git's object id, a second-preimage check of objects git accepted
		h = sha1.New() //nolint:gosec // git's object format
	}
	_, _ = fmt.Fprintf(h, "%s %d\x00", kind, len(body)) // a hash never fails a write
	_, _ = h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// parseCommit returns a commit's tree and parents, from its headers.
func parseCommit(body []byte) (tree string, parents []string, err error) {
	header, _, _ := bytes.Cut(body, []byte("\n\n"))
	for line := range strings.SplitSeq(string(header), "\n") {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "tree":
			if tree != "" || checkID(value) != nil {
				return "", nil, errors.New("not one tree")
			}
			tree = value
		case "parent":
			if checkID(value) != nil {
				return "", nil, fmt.Errorf("a parent %q that is no object id", value)
			}
			parents = append(parents, value)
		}
	}
	if tree == "" {
		return "", nil, errors.New("no tree")
	}
	return tree, parents, nil
}

// lookup finds name in a tree's entries ("<mode> <name>\0<raw id>").
func lookup(tree []byte, name string, rawLen int) (mode, id string, found bool, err error) {
	for len(tree) > 0 {
		sp := bytes.IndexByte(tree, ' ')
		nul := bytes.IndexByte(tree, 0)
		if sp < 0 || nul < sp || nul+1+rawLen > len(tree) {
			return "", "", false, errors.New("a malformed entry")
		}
		if string(tree[sp+1:nul]) == name {
			return string(tree[:sp]), hex.EncodeToString(tree[nul+1 : nul+1+rawLen]), true, nil
		}
		tree = tree[nul+1+rawLen:]
	}
	return "", "", false, nil
}

// checkID refuses anything but a full lowercase object id, which git cannot
// read as a revision or an option.
func checkID(id string) error {
	if len(id) != 40 && len(id) != 64 {
		return fmt.Errorf("%q is not a full object id", id)
	}
	for _, c := range id {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return fmt.Errorf("%q is not a full object id", id)
		}
	}
	return nil
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := ids[:0:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// Ancestors returns head and every commit in its history, each with its
// parents in order, read from its own verified bytes (#269). The commits are
// the ones `rev-list` names, closed under their verified parents: a history
// git cut short (a shallow clone) or lied about is an error, and so is one
// of more than limit commits.
func (s Store) Ancestors(ctx context.Context, head string, limit int) (map[string][]string, error) {
	history, err := s.history(ctx, head, limit)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(history))
	for id, c := range history {
		out[id] = c.parents
	}
	return out, nil
}

// commitOf is one verified commit of a history: its tree and parents.
type commitOf struct {
	tree    string
	parents []string
}

// history reads head and its history verified, as Ancestors says.
func (s Store) history(ctx context.Context, head string, limit int) (map[string]commitOf, error) {
	if err := checkID(head); err != nil {
		return nil, err
	}
	res, err := s.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"rev-list", "--end-of-options", head}, Dir: s.Dir,
	})
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(res.Stdout)
	if len(ids) > limit {
		return nil, fmt.Errorf("%d commits in %s's history, more than the %d kiln reads", len(ids), head, limit)
	}
	commits, err := s.read(ctx, ids, "commit")
	if err != nil {
		return nil, err
	}
	if _, ok := commits[head]; !ok {
		return nil, fmt.Errorf("rev-list did not name %s itself", head)
	}
	out := make(map[string]commitOf, len(commits))
	for id, c := range commits {
		tree, parents, err := parseCommit(c.body)
		if err != nil {
			return nil, fmt.Errorf("commit %s: %w", id, err)
		}
		for _, p := range parents {
			if _, ok := commits[p]; !ok {
				return nil, fmt.Errorf("commit %s's parent %s is not in the history git listed", id, p)
			}
		}
		out[id] = commitOf{tree: tree, parents: parents}
	}
	return out, nil
}

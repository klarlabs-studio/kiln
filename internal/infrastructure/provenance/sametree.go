package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
)

// sameTreeHistory bounds the history read to place the first parent below
// the proven parent: a pull request's head is rarely far from its base.
const sameTreeHistory = 5000

// SameTree is ADR 0021's check (ports.SameTreeProofs): git read through
// gitobj, which verifies every object it reads and ignores replace refs, and
// the parent's proof through `warden verify`. It only reads.
type SameTree struct {
	// Warden runs the warden executable; Git runs git.
	Warden, Git execx.Runner
	// Binary is the warden executable (KILN_WARDEN).
	Binary string
	// TrustedKeys are the operator-pinned signers (KILN_TRUSTED_KEYS).
	TrustedKeys []string
}

// NewSameTree builds the check over one runner for both.
func NewSameTree(r execx.Runner, binary string, trustedKeys []string) *SameTree {
	if binary == "" {
		binary = "warden"
	}
	return &SameTree{Warden: r, Git: r, Binary: binary, TrustedKeys: trustedKeys}
}

// Evaluate implements ports.SameTreeProofs.
func (s *SameTree) Evaluate(ctx context.Context, repoDir, sha string) ports.SameTreeFinding {
	parent, first, stopped := s.candidate(ctx, repoDir, sha)
	if stopped.StoppedBy != 0 {
		return stopped
	}
	found := ports.SameTreeFinding{Parent: parent}
	if stop, why := s.parentProof(ctx, repoDir, parent, first); stop != 0 {
		found.StoppedBy, found.Reason = stop, why
	}
	return found
}

// candidate finds the parent with sha's tree (condition 1) and checks that
// sha's first parent is in its history (condition 2).
func (s *SameTree) candidate(ctx context.Context, repoDir, sha string) (parent, first string, f ports.SameTreeFinding) {
	objects := gitobj.Store{Runner: s.Git, Dir: repoDir}
	if !isFullSHA(sha) {
		return "", "", noCandidate("not a full commit id")
	}
	tree, parents, err := objects.Commit(ctx, sha)
	if err != nil {
		return "", "", noCandidate("cannot read " + shortSHA(sha) + ": " + run.WithoutOutput(err))
	}
	if len(parents) < 2 {
		return "", "", noCandidate(fmt.Sprintf("%s is not a merge commit", shortSHA(sha)))
	}
	first = parents[0]
	for _, p := range parents[1:] {
		ptree, _, err := objects.Commit(ctx, p)
		if err != nil {
			return "", "", noCandidate("cannot read the parent " + shortSHA(p) + ": " + run.WithoutOutput(err))
		}
		if ptree == tree {
			parent = p
			break
		}
	}
	if parent == "" {
		return "", "", noCandidate("no parent has the tree of " + shortSHA(sha) + ": main moved before the merge")
	}
	history, err := objects.Ancestors(ctx, parent, sameTreeHistory)
	if err != nil {
		return "", "", stopWith(parent, 2, "cannot read the history of "+shortSHA(parent)+": "+run.WithoutOutput(err))
	}
	if _, ok := history[first]; !ok {
		return "", "", stopWith(parent, 2, fmt.Sprintf("the first parent %s is not an ancestor of %s: "+
			"the head was not gated on the base it was merged into", shortSHA(first), shortSHA(parent)))
	}
	return parent, first, ports.SameTreeFinding{}
}

// sameTreeVerdict is the part of warden verify --json the check reads.
type sameTreeVerdict struct {
	Validated bool   `json:"validated"`
	Trusted   bool   `json:"trusted"`
	Scope     string `json:"scope"`
}

// parentProof asks warden whether parent's note is signed by a pinned key
// (condition 3), full scope, and ran every step the policy at first runs
// (condition 4).
func (s *SameTree) parentProof(ctx context.Context, repoDir, parent, first string) (int, string) {
	if len(s.TrustedKeys) == 0 {
		return 3, "no pinned key (KILN_TRUSTED_KEYS): no proof can be trusted"
	}
	help, err := (&Tree{Runner: s.Warden, Binary: s.Binary}).verifyHelp(ctx)
	if err != nil {
		return 3, s.Binary + " could not be asked: " + run.WithoutOutput(err)
	}
	if !strings.Contains(help, "-against") || !strings.Contains(help, "-require-reference-steps") {
		return 4, s.Binary + " verify has no --against: the parent's steps cannot be compared with the policy; upgrade warden"
	}
	res, err := s.Warden.Run(ctx, execx.Cmd{
		Name: s.Binary,
		Args: []string{"verify", "--commit", parent, "--key", strings.Join(s.TrustedKeys, ","),
			"--against", first, "--require-reference-steps", "--json"},
		Dir: repoDir,
	})
	var v sameTreeVerdict
	parsed := json.Unmarshal([]byte(res.Stdout), &v) == nil
	var notFound *execx.NotFoundError
	switch {
	case errors.As(err, &notFound):
		return 3, s.Binary + " is not on PATH: the parent's proof cannot be checked"
	case !parsed:
		return 3, "warden verify gave no verdict for " + shortSHA(parent)
	case !v.Validated || !v.Trusted:
		return 3, "the note on " + shortSHA(parent) + " is not signed by a pinned key"
	case v.Scope != "full":
		return 4, fmt.Sprintf("the note on %s has scope %q, not full", shortSHA(parent), v.Scope)
	case err != nil:
		return 4, "warden refused the note on " + shortSHA(parent) + " against the policy at " + shortSHA(first) +
			": " + firstLine(res.Stderr)
	}
	return 0, ""
}

// noCandidate is condition 1 failing: no parent to count.
func noCandidate(reason string) ports.SameTreeFinding {
	return ports.SameTreeFinding{StoppedBy: 1, Reason: reason}
}

func stopWith(parent string, condition int, reason string) ports.SameTreeFinding {
	return ports.SameTreeFinding{Parent: parent, StoppedBy: condition, Reason: reason}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if line == "" {
		return "no reason given"
	}
	return line
}

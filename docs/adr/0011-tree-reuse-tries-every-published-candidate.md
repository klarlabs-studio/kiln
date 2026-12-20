# ADR 0011: Tree-keyed reuse tries every published candidate

- Status: proposed (2026-12-16)
- Deciders: owner
- Issue: #216 (follow-up of #215, part of #190). Builds on
  [ADR 0008](0008-tree-keyed-proofs.md); the warden half is
  `warden verify --proof-key tree --exclude` (warden ADR 0010 §6).

## Context

Several commits can share a tree: a branch pushed again, a rebase to the
same tree, a pull request head and its re-push. warden's tree-keyed verify
lends the first candidate in notes order that qualifies. ADR 0008 §5 lets a
reuse stand only when the remote holds exactly the note the box verified.
So if that first candidate's note never reached the remote (a local proof, a
failed push), Kiln refused the reuse and ran the gate, even when a later
candidate had a published note that would qualify. While the unpublished
candidate existed, every commit with that tree was gated. That costs time,
never safety.

Two ways to fix it in warden: return every qualifying candidate, or let the
caller exclude candidates. Returning a list would make Kiln pick a proof
from one answer and then rest the reuse on a second verify that might pick
another; the note-binding pair of verifies (#199, #210) would have to be
redone per item. Exclusion keeps the existing protocol unchanged: each ask
is one verify that names one commit, and Kiln binds that one note as before.

## Decision

1. **warden takes `--exclude C[,C…]`** on a tree-keyed verify. An excluded
   candidate is skipped and reported as `excluded by the caller`. Exclusion
   only narrows reuse: it never makes a candidate eligible and never touches
   the commit's own note. A commit that does not resolve fails the verify.

2. **Kiln excludes only a candidate whose note is not the published one.**
   That is, the remote answered and holds no note for it, or holds another
   note for it. Kiln then asks again with that candidate excluded, and binds
   the next candidate exactly as ADR 0008 §5 binds the first: read its note,
   verify again under the same exclusions, require the same commit and the
   same note before and after, and that exact note on the remote.

3. **Everything else ends the search and runs the gate:** a refusal by
   warden, a second verify that names another commit or none, a note that
   changed during verify, a remote that could not be asked, a checkout with
   no remote at all (no candidate can ever be published there), a warden that
   lends a commit it was told to exclude, and more than 8 candidates (each
   costs two verifies; a tree proven that often without publishing is better
   served by one gate run).

4. **Support is detected, and the fallback is today's behaviour.** Kiln
   passes `--exclude` only to a warden whose `verify -h` scopes it to the
   tree key ("with --proof-key tree…:", warden#443, kiln#260, kiln#256), and
   only full commit ids. warden#448's `-exclude` serves the equivalent key
   alone and refuses the tree key; kiln does not send it there. Without it,
   kiln refuses the second ask itself, so the first candidate decides and the
   gate runs, as before.

## Consequences

- A tree with an unpublished proof no longer blocks reuse of a published one
  for every later commit with that tree.
- Every safety rule of ADR 0008 holds for each candidate: trusted config
  only, exact runner match (warden), never for forks, one bound note on the
  remote, and any doubt runs the gate.
- Tree reuse refuses on a box with no remote, while the commit's own note only
  warns there (a first `kiln run` on a new repository): a reuse is a claim
  about another commit that nobody else could check without the remote.
- The bound on candidates caps the extra verify cost at 16 calls per run.

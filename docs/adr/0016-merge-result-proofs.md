# ADR 0016: A proof of the merge result stands for the update-branch commit

- Status: accepted (2026-12-18)
- Deciders: owner
- Issue: #208, option 1 (owner's go, 2026-12-18). Builds on
  [ADR 0008](0008-tree-keyed-proofs.md) and [ADR 0011](0011-tree-reuse-tries-every-published-candidate.md).
  It needs a warden change, filed as klarlabs-studio/warden#446, and
  it touches #239 (warden names the note it lent) and #241 (object
  substitution in the clone).

## Context

The owner's model: warden governs integration, because a pull request is
gated by warden's pre-push attestation. Kiln is the final bundle builder and
signer, and RollOps releases. So Kiln's build slot belongs to `main`, tags,
and pull requests with no trusted note. It should never re-prove what warden
already attested.

**The evidence (netrun, 2026-12-18):**
1. #189 was proven locally through the armed warden pre-push gate (28 min,
   provenance published), so Kiln could skip it on its exact note.
2. Then `main` moved, and netrun's branch protection requires branches to be
   up to date.
3. `gh pr update-branch` made a merge commit on GitHub: M = merge of `main`
   into the pull request, parents `[H, B]` (the pull request head, then the
   base). No note covers M, so Kiln proved it in full.

In a merge train, every position pays a full run, and the local attestation
is wasted.

**Why tree reuse (ADR 0008, warden ADR 0010) does not cover it:**
- **The tree differs.** tree(M) is the merge of H and B. It is not tree(H),
  and no noted commit has it.
- **The fingerprint and runner differ.** Tree reuse also requires the proof's
  fingerprint and runner identity to equal the verifier's: "in practice that
  is the box that made it". A proof made by the operator's local pre-push
  gate never matches a Kiln box's runner identity, which is a hash of the box
  config and environment. So even a note covering tree(M) would be refused.

**What Kiln trusts today without a fingerprint:** the commit key. A note
signed by a pinned key, full scope, for exactly that commit. That trust is
what made #189's skip valid: whoever holds a pinned key ran the full gate on
exactly that commit, wherever it ran.

## Decision

1. **What warden must attest: the merge result, as an equivalent commit.**
   Warden's gate (opt-in by a caller flag, as in warden ADR 0010 §1, never by
   `.warden.yaml`) is given the base it will be updated against, e.g.
   `--merge-result origin/main`. When the pushed head H is behind it, the
   gate:
   - builds M′, the commit `gh pr update-branch` would make: `merge(H, B)`,
     with parents `[H, B]` and the tree git's merge produces;
   - runs the full gate on M′, in M′'s worktree. Every step therefore sees
     exactly what it would see on GitHub's M: the same tree, the same
     parents, the same history, the same diff against the base and the same
     branch;
   - writes the record for M′;
   - makes M′'s object reachable for the verifier (warden decides how, for
     example a `refs/warden/merge/*` ref pushed with the note).

   With no merge needed (H already contains B) nothing changes.

2. **The equivalence warden verifies.** `warden verify --commit C
   --proof-key equivalent --key K` (name to be settled in warden) accepts the
   record of a noted commit P for C only when all of these hold:
   - P's record verifies under a pinned `--key`, is full-scope and local (not
     external, not a re-attestation), and attests P;
   - `tree(C) == tree(P)`;
   - the ordered parent lists of C and P are equal;
   - the base parent is on the anchor's first-parent line (warden ADR 0010
     §5), so a crafted "base" cannot stand in for `main`.

   There is no fingerprint and no runner identity. The trust is the commit
   key's: what differs between C and P is only commit metadata (the id, the
   message, the author and the dates), which no tool or environment check
   covers anyway.

   The result names P as `proven_commit` with `proof_key: equivalent`. A
   refused candidate is reported by name, as for tree reuse.

3. **The accepted limit is commit metadata.** A step that reads the commit's
   own id, message, author or date (`git rev-parse HEAD` embedded in a
   version, `git log -1 --format=%s`) can judge M and M′ differently. Warden
   cannot see this inside a test or a script (warden ADR 0010 §5 says the
   same of history). A repository with such a step lists it under
   `commit_scoped:`, and warden then refuses the equivalence. Unlike tree
   reuse, steps that read history or the diff (`rebase`, `credentials`,
   delta scans, agent review) stay valid, because both are identical.

4. **Kiln's side.** It is the tree-key path with another verify:
   - Opt-in per box, never per pipeline, like `KILN_PROOF_KEY=tree`. Settled
     with warden#448: `KILN_PROOF_KEY` is `equivalent` or
     `tree,equivalent` (a list; the tree key is asked first).
     Setting it on a live box needs the owner's go.
   - Only for a trusted head, and only when the commit's own note did not
     stand. A fork's run never uses it.
   - The lent proof rests on one note object, as every reuse does (#199,
     #210, #213, #216):
     - P's note as the box held it before and after verify;
     - verified itself as that exact object, staged alone and re-hashed
       (#240);
     - held by the remote in that same version;
     - and warden posting no status of its own (only a gate run posts it).

     A second verify must lend the same P. Candidates whose note the remote
     lacks are excluded and warden is asked again (ADR 0011).
   - **Kiln checks the equivalence itself too.** It reads C's and P's
     parents and trees from git: equal parent lists, equal trees. Its own
     remote pin must show the base parent B as an ancestor of the watched
     branch's head (`remoteref`, #220). A warden bug or a stale verify cannot
     then lend a proof across a different merge.
   - The run records `proven_by` = P, as for tree reuse, and the `Kiln /
     Prove` check names it. No source summary is attached for C (#242): the
     proof is P's.

5. **What this does not change.** Pull requests with no trusted note are
   proved by Kiln as before. The default branch is still built after a merge;
   an up-to-date merge of M is tree reuse (ADR 0008). Tags are unchanged.

## Consequences

- A merge-train position whose head was gated locally against the current
  `main` costs Kiln no gate run after `update-branch`. If `main` moves again
  before the update, the merge differs, nothing matches, and Kiln proves it.
  That costs time, not safety. The operator's gate should therefore run
  after the previous position merged, which is the train's order anyway.
- GitHub's merge and git's must produce the same tree. Kiln and warden
  compare trees, so a difference (a conflict resolution, another merge
  strategy) is a refusal, never a wrong reuse.
- **Residuals carried over:**
  - warden's verify reads the notes ref, and Kiln binds the exact object
    afterwards (#239). Since closed: the verify a loan rests on is pinned to
    that object (`--note-object`, warden#449), read hash-verified
    (warden#455);
  - trees and parents are read from the clone's object database, which an
    untrusted run can substitute on macOS (#241). Kiln's own check now
    reads verified objects (`gitobj`: each commit on the way hashed
    against its id, and each first-parent hop read from the verified
    bytes); warden's verify still reads the clone.
- Until warden ships the flag and the verify, Kiln changes nothing. The Kiln
  code lands with a warden version check, as `--exclude` did (ADR 0011).

## Alternatives

- **Tree reuse with the merge tree recorded on H's note.** The tree matches,
  but the fingerprint and runner identity of a local gate never match a box,
  so it would not help the owner's case. It would also make H's record judge
  a tree that is not H's.
- **Relax branch protection's up-to-date rule, and let Kiln prove the merged
  result on `main` once.** This needs no change in either tool. But it moves
  the risk to `main`: a pull request that passed alone can break `main`
  after merging. It is the owner's call on repository settings, not this
  ADR's.
- **The supervisor updates branches locally through the gate.** This works
  today: the merge commit is pushed with its own note, and Kiln skips it on
  the commit key. It costs a local gate run per position, and it is the
  stop-gap until this ADR lands.

# ADR 0008: Tree-keyed proofs, opt-in per box

- Status: proposed (2026-12-16)
- Deciders: owner
- Issue: #191 (part of #190). Kiln half of warden#431, decided in
  [warden ADR 0010](https://github.com/klarlabs-studio/warden/blob/main/docs/adr/0010-tree-scoped-proofs.md);
  respects warden ADR 0011 (#436).

## Context

Kiln keys every proof by its commit. After a merge train merges an
up-to-date pull request, the push to main is a new commit whose tree is the
one the box just proved, and it costs a full gate run. On netrun on
2026-12-15, 11 of 36 runs were this case (#190).

warden ADR 0010 adds a tree-scoped proof: `warden run --proof-key tree
--runner ID` records a signed scope beside the note, and `warden verify
--proof-key tree --branch B --runner ID --key K` accepts a proof of P for C
when the tree, the resolved policy, the warden version, the tools, the
platform and the runner match, the signer is pinned, the proof is full and
local, and no step is commit-scoped. It leaves three things to Kiln (§4, §6):
who turns the mode on, a runner identity that covers what warden cannot see,
and a guarantee that untrusted runs are never signed with a pinned key.

## Decision

1. **Who turns it on.** `KILN_PROOF_KEY=tree` in the box's environment,
   carried by `kiln box install`. Never a pipeline field: the pipeline can
   come from the commit under test (ADR 0005). Unset or `commit` changes
   nothing.

2. **When it is used.** Only after the commit's own note did not stand, only
   for a trusted head (a push, a tag, a same-repo pull request), and only on
   a warden whose `verify -h` lists `-proof-key`. Otherwise the run is proved
   under the commit key, with no flags a warden would reject. A gate that runs
   records a tree scope under the run's runner identity, so the next commit
   with that tree can reuse it.

3. **The runner identity** is `kiln-runner-v1:sha256:` and a digest of kiln's
   version, the platform, the environment the gate runs with under the run's
   isolation policy, the warden binary's content, the content of the
   toolchain front ends on PATH (go, git, node, python3, cargo, make, docker,
   …, absent ones as absent), and the pipeline's `prove` and `services`
   sections. The environment comes from the same function the prover builds
   the gate's environment with. Secret-named variables count by presence
   only: the identity is in a public note. Per-session variables (a terminal,
   a shell level, kiln's log level) are left out; everything else counts.

4. **Trust.** A fork's gate never records a tree scope and is never offered
   one. Its warden runs with a fresh, empty `WARDEN_CONFIG_DIR`, so its note is
   signed with a throwaway key that nobody pins (warden ADR 0010 §6).

5. **Verify and fall back.** Kiln asks `warden verify --proof-key tree
   --branch HEAD --runner ID --key KILN_TRUSTED_KEYS --json`. `HEAD` because
   Kiln gates a detached worktree, where warden resolves the policy for the
   branch `HEAD`; P's fingerprint was computed for it, and C's must be too.
   Kiln accepts only an answer that is validated, trusted, local, full-scope,
   reached through the tree key, names another full commit id, and lists no
   `not_rechecked` steps (warden ADR 0011). The reuse rests on one note
   object, as a skip of a commit's own note does (#199, #210): Kiln learns P
   from a first verify, reads P's note on the box, verifies again, and
   requires the same P, the same note on the box after, and exactly that
   note on the remote. A remote holding another note for P (P gated twice),
   or a note replaced during verify, runs the gate. Kiln also requires a
   warden configuration that does not post its own status, because only a
   gate run posts that status, and runs the gate while recovering from a
   run whose note did not reach the remote. Anything else runs the gate.
   When several commits share the tree and the one warden lends is not the
   published one, Kiln excludes it and asks again ([ADR 0011](0011-tree-reuse-tries-every-published-candidate.md), #216).

6. **What it says.** The `Kiln / Prove` check succeeds with the title "gate
   satisfied by the proof of P (identical tree)". The ledger records
   `proven_by: P` beside `skipped`, so reuse is counted apart from a commit's
   own note and from a republished one (#188).

## Consequences

- **A pull request head's proof does not stand for the push to main.** A
  same-repo pull request's gate runs without secrets, with `KILN_ISOLATED=1`
  and on the untrusted Go cache. A push's gate has secrets and the trusted
  cache. Those are different environments: a test can skip itself when
  isolated, and the untrusted cache is the one a fork can write. So they are
  different runners, and the merge case of #190 is refused by design. Reuse
  works between gates of the same kind: a re-push or a rebase to an identical
  tree, a branch pushed again, main after a push of the same tree. Getting the
  merge case needs a change to what a pull request gate is (run same-repo
  heads with the push environment, or a third cache), which is an owner's
  decision on isolation, not this ADR's.
- Eligibility is also limited by warden: a gate with `credentials`,
  `rebase`, an agent step, or an opaque step not declared `tree_safe:` is
  never reused (warden ADR 0010 §5). Measure the time saved after rollout.
- Any change to the box (a `brew upgrade`, a new variable, a kiln release, an
  edited `prove.setup`) voids reuse until the next gate records a new proof.
  That costs one gate run each time and nothing else.
- Every trusted run hashes the toolchain binaries, a fraction of a second.
- A fork's code on an unconfined host (macOS) can still read the box's warden
  key file. That is the confinement gap (threat model B2), not something
  this changes.
- An artifact published on a reused proof has no warden VSA attached: warden
  attests C's own note, and C has none. Its build provenance still records
  `sourceGate.reproved: false` and names P in the reason.

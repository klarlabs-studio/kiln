# ADR 0021: A merge commit with its proven parent's tree reuses that proof

- Status: **Accepted** (owner, 2026-12-26): option B, built after 0.16.0. Step 1, the dry count (`KILN_SAME_TREE=dry`, see [isolation.md](../isolation.md)), skips nothing; the reuse comes after the owner has read a box's count.
- Deciders: owner
- Issue: #373 part 2a and its comment of 2026-12-26. Related: ADR 0008 (tree-keyed proofs), ADR 0016 (merge-result proofs), ADR 0011.

## The decision asked for, in plain words

**When a pull request is merged with a merge commit while main has not moved, the merge commit has exactly the tree the pull request's head had. Should the box accept the head's proof for the merge commit instead of running the whole gate again?**

- **Today:** no. The box looks for a trusted note on the merge commit itself, finds none (the gate proved the head, not the merge), and re-runs the full gate. `KILN_PROOF_KEY=tree` (ADR 0008) doesn't help: it requires the same *runner* (kiln version, platform, environment, tools, pipeline). The head was proved by the operator's own pre-push gate, on the operator's shell, never by the box. `KILN_PROOF_KEY=equivalent` (ADR 0016) needs a gate run with `--merge-result`, which nobody runs.
- **Proposed:** yes, but only under every condition in *What must match*. Then the merge commit runs only its commit-scoped steps and publishes as it does today.

## What it changes about what counts as a proof

Today a skip means "this exact commit, or a commit the box itself proved under the same runner, passed the gate". With this decision it would also mean: **"another commit with the same content passed the gate on another machine (the operator's), signed by a key the operator pinned."**

### The risk, in plain words

1. **A different environment.** The operator's gate ran with the operator's shell environment: other variables, other services reachable, perhaps a secret the box doesn't have or the other way round. A check whose result depends on the environment (an integration test that skips without a database, a step that reads a token) may have passed there where it would have failed on the box, or been skipped there. The note records which steps ran and passed, not what each step could see.
2. **Different tools, if allowed.** If the operator's go, node or warden were a different version from the box's, the proof is for those versions. This decision does **not** allow that (see below), so this risk stays closed.
3. **A different base.** Some steps depend on the base (a changed-files lint, a diff check). They are safe only if the head's gate saw the same base the merge commit has. Condition 2 below makes that exact.
4. **Trust in the operator's machine.** The proof is only as good as the machine that ran it. Today that is already true for every skip of a commit's own note (the note comes from the same pre-push gate), so this adds no new signer, only a new *use* of the same signature.

So the new risk is mainly (1): **checks that behave differently in the operator's environment than in the box's.**

## What must match (proposed)

All of these, or the gate runs as today:

1. **Content:** the merge commit's tree equals the tree of the parent whose proof is used.
2. **Base:** the merge commit's first parent (main before the merge) is an ancestor of that parent. Main had not moved, so the head's gate saw the same base, and the merge itself introduced nothing.
3. **Signature:** the parent's warden note is signed by a key in `KILN_TRUSTED_KEYS` (retired keys as ADR 0010/#323 allow), confirmed on the remote, as for any skip.
4. **Completeness:** the note is full-scope, lists no `not_rechecked` steps, and its step list contains every step the box's pipeline would run for a push. A gate that skipped a step on the operator's machine doesn't count.
5. **Policy:** warden's resolved policy fingerprint for `main` equals the one in the note (warden resolves its policy per branch).
6. **Platform and tools:** the note's platform, warden version and toolchain versions equal the box's. **Not required: the environment** (risk 1 above). That is the one thing this decision accepts.
7. **Trusted push only:** a push to the watched branch. Never a fork, never a pull request, never a tag (a tag keeps its own rules from #374).

What still runs: the commit-scoped steps (warden's commit-scoped list), the start checks, and the publish.

## What it saves, measured (box ledgers, 2026-12-19 14:00 to 2026-12-26 14:00 UTC)

- Read from the 16 box ledgers and their clones, read-only.
- **One box ran gated pushes in those 7 days: 10 runs, 275 minutes of gate time (about 27 minutes each).**
- **All 10 were merge commits whose tree equals a parent's, and that parent carries a warden note.** So all 10 would be candidates.
- 5 of the 10 failed (load or flaky tests): each one was a repeat of a proof that had already passed, failing on the box's load, not on the content.
- The other 15 boxes had no gated push in the window: their pushes were skipped by notes, or they had no pushes.
- **Not yet measured:** whether each parent's note meets conditions 3 to 6 (signature, full scope, step list, tools). The measurement checked only that a note exists. Before the code, a dry check would count how many of the 10 pass all conditions.

## Options

- **A. Accept as written:** the environment may differ, everything else must match. Saves the measured case (about 4.5 h of gate time a week on one box, and its 5 load failures).
- **B. Accept, and also require named environment variables to match** (a list in the box's settings, for example the database URL a gate needs). Closes most of risk 1 for a box whose checks depend on known variables; more setup per box.
- **C. Reject:** keep re-proving. The cost stays as measured.

**Decided: B** (owner, 2026-12-26), with an empty list meaning A, so a box whose checks don't depend on the environment gets the saving at once, and one whose checks do names what must match.

## Not decided here

- Squash merges: a squash commit has the head's tree but is not a merge and has one parent, which is old main. Condition 2 would need another form. Left out until measured.
- Pull requests merged after main moved: the tree differs, so this never applies; ADR 0016's merge-result proof is the answer there.

## Dry check of the 10 runs against conditions 2 to 6 (2026-12-26, read-only)

**Method.** I worked in a scratch clone of the box's repository, with the box's warden notes and, separately, the remote's notes. The box's pinned key came from its unit (`KILN_TRUSTED_KEYS`, one key; `KILN_PROOF_KEY` is not set). For each merge commit and its same-tree parent, I ran:
- `warden verify --commit <parent> --key <pinned> --against <first parent> --require-reference-steps --json`;
- a comparison of the parent's note with the box's own note on the merge commit, where the box wrote one (7 of the 10 runs; the 3 that failed early wrote none).

The 10 runs are 8 commits; two commits ran twice.

| Condition | Result |
|---|---|
| 1. Same tree | 10 of 10 (from the first measurement). |
| 2. Base: main before the merge is an ancestor of the parent | **10 of 10.** |
| 3. Signed by the pinned key, and the note on the remote | **10 of 10:** validated, trusted, signer = the pinned key, note present in the remote's `refs/notes/warden`. |
| 4. Full scope, nothing not rechecked, every step of the push | **10 of 10:** scope `full`; `--require-reference-steps` against main's policy passed. It compared step names only: these notes record no step outcomes. Where the box wrote a note (7 runs), its steps equal the parent's, and so do the dependency digests. |
| 5. Policy fingerprint for main | **Not checkable from these notes.** A commit-key note records no policy fingerprint. The policy file is the same, because the tree is, but warden's policy *as resolved for main* isn't recorded. |
| 6. Platform, warden, tools | **Partly checkable.** The warden version is recorded and is the same in all 7 comparable runs (v0.53.0 in 4, v0.52.0 in 3). Platform and tool versions aren't recorded in a commit-key note. |

**What this means for the decision.**
- On conditions 2 to 4, every measured run would have qualified.
- Conditions 5 and 6 can't be checked from what the operator's gate records today. In warden they come only with a tree-scoped proof (`--proof-key tree --runner ID`, ADR 0008), which the pre-push gate doesn't write. So the ADR needs one of three things:
  - **(i)** the operator's pre-push gate also writes a tree scope with a runner identity that leaves out the environment. That's a warden or hook setting, plus the runner definition this ADR settles.
  - **(ii)** kiln accepts conditions 5 and 6 as "same warden version, and the policy file equal by tree". That's weaker: tools may differ.
  - **(iii)** drop 5 and 6. Not recommended.
- **Decided with B:** (i). Until (i) exists, nothing is reused, so nothing changes. The measured saving (10 runs, 275 min a week on one box) arrives once the operator's gate records the scope.

## Decision

**Option B, with (i)** (owner, 2026-12-26):
- **When it reuses:** a push to the watched branch reuses the proof of the merge commit's same-tree parent only when conditions 1 to 7 hold. Condition 5 and the platform and tools of condition 6 are read from a tree scope that the operator's gate records, with a runner identity that leaves out the environment.
- **The environment:** each box can name variables that must match; an empty list means none.
- **No scope, no reuse:** without a recorded scope nothing is reused, and the gate runs as today.
- **Order:**
  1. The build starts after 0.16.0 is released.
  2. Before a box skips anything, the box runs the check as a dry count on its own ledger and log: which runs would have been reused, and which condition stopped each of the others. That count goes to the owner before the reuse is turned on for that box.

## Either kind of proof (owner's rule, 2026-12-26)

kiln checks a delivered proof; it never writes a gate record of its own (ADR 0022). The reuse reads the parent's proof as delivered:

- **Conditions 1 to 4 and 7:** from the parent's warden note and git, as the dry count does now.
- **Conditions 5 and 6:** from the note format of warden 0.56 (`provenance/v2`), which carries the policy digest and the runner (platform, warden version, tool digests) inside its signature. Until a box's notes are v2, they come from a tree scope (`--proof-key tree`), or they stay unrecorded and nothing is reused.

The same checker serves ADR 0022: a box that checks v2 notes itself gets the reuse without the warden program on the machine.

## A known difference to warden's own reuse (`runner.operatorConfig`)

warden's note format 2 records, in its runner, `operatorConfig`: a digest of settings outside the tree that can change what a step sees, such as git's line endings, a filter driver, or warden overrides in the environment. warden's own reuse of a proof for another commit requires it to be equal (warden ADR 0013).

kiln's reuse doesn't compare it: the owner's decision for condition 6 leaves the environment out. In that one case kiln is **more lenient than warden**. A same-tree parent whose gate ran under other operator settings can stand in for the merge's gate in kiln, where warden would refuse to lend it.

The format says that reuse for another commit isn't part of it, and that each reader needs its own rules, so this is kiln's rule, not a misreading. Condition B's list of variables a box can name is where an operator closes the gap for settings that matter to their checks.


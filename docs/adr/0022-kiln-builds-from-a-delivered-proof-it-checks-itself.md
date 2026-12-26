# ADR 0022: kiln builds from a delivered proof it checks itself

- Status: **Accepted** (owner, 2026-12-26): option A.
- Deciders: owner
- Issue: #402. Related: ADR 0008 (tree-keyed proofs), ADR 0021 (same-tree merges), warden's note format v2 (warden 0.56, `docs/note-format.md` in warden).

## Context

Warden proves; kiln builds and signs. Each tool must do its whole job alone. It may use the others where its user chooses, but never because they are wired in or required.

**Until this decision, kiln couldn't build anything without warden:**
- `prove.from: warden` was the only accepted gate;
- kiln checked every proof by running the `warden` program;
- `kiln doctor` and kilnd's `/ready` failed without it.

A valid signed proof for a commit was of no use on a machine without warden.

## Decision

1. **The input is a documented standard statement.** From warden 0.56, warden's note in `refs/notes/warden` is a DSSE envelope (`application/vnd.in-toto+json`) holding an in-toto `Statement/v1` with the predicate `https://warden.klarlabs.de/provenance/v2`, documented in warden's `docs/note-format.md` with a schema and shared test vectors. warden is the first producer; any other tool or CI may deliver the same statement. kiln names no producer.
2. **kiln checks it itself,** with no warden program on the machine:
   - **The signature:** against the operator's pinned keys (`KILN_TRUSTED_KEYS`), matched by the public key itself. The key id is only a hint.
   - **The subject:** exactly one subject, the full id of the commit being built.
   - **The tree:** the commit's tree, read by kiln from the commit object, equals the tree in the predicate. Never a second digest in the subject.
   - **The run:** a gate run (not external, not re-attested), full scope, and nothing "not rechecked". Every required step was executed, not cached, predicted or skipped.
   - **A retired key** counts only up to the last commit it signed, read from git's history, not by time.
   - **Only version 2 is accepted.** Anything else is refused: an older note, an unknown version, field or value, a duplicate key, data after the JSON.
   - **The verdict fields:** the predicate carries none, and kiln computes its verdict itself.
3. **No proof, no build,** by default. A push or tag without a statement that passes is refused before anything is built, saying what was looked for and where.
   - A plan may choose to build without a proof. The signed provenance and an image annotation then say "no source proof", and a verification policy that requires a source proof refuses that image.
   - Never silent.
4. **Running warden on the box stays an option.** `prove.from: warden` keeps working as before, including today's `warden verify` for notes written before 0.56.
5. **Nothing changes on a box until the owner switches it.** A box uses the new checker only when its plan says so.
6. **Same-tree merges (ADR 0021)** read the parent's delivered statement through the same checker. Its policy digest and runner fields give conditions 5 and 6.

## Shared test vectors

- warden publishes them in its repository: per case, an envelope, the inputs (commit, tree, pinned keys, clock, required steps) and the expected verdict with a reason code. Test keys only.
- kiln's CI runs all of them from a copy pinned to a warden commit.
- **kiln may refuse more than warden, listed by name. It never accepts what warden refuses.**

## Upgrade order (once)

A warden older than 0.56 refuses the new note, so:
1. **Checkers first:** every warden that checks notes goes to 0.56, then kiln with the new checker. Both read old and new notes.
2. **Writers last:** only then does any machine write v2 notes.

## Consequences

- kiln builds on a machine without warden, from any producer's statement that passes.
- **Two checkers of one format:** held together by the shared vectors. kiln refuses what it doesn't know.
- **What kiln can't judge alone:** which steps warden's policy requires for a branch. kiln reads warden's signed answer for that, or step names the plan lists itself.

## Options considered

- **A, chosen:** kiln checks the v2 statement itself; any producer may deliver it.
- **B:** kiln accepts statements only from other CI, and warden boxes keep running the warden program. Rejected: it meets the rule only halfway.
- **C:** keep warden required. Rejected: it breaks the rule.
- **A first version,** in which kiln ran a check command and signed its own record, was turned down. It would have made kiln a second prover.

# ADR 0018: An operator's retry request

- Status: **Accepted** (owner, 2026-12-22)
- Deciders: owner
- Issue: #194, option A (owner's decision, 2026-12-22): `kiln retry`, through a request file in a directory only the operator can write. The 6-failure fallback to daily retries stays.

## Context

A box retries a failed commit on its own schedule (`engine.Decide`):
- a commit's own failure: when the inputs change, else daily;
- the box's failure: 15 minutes doubling to hourly, then daily after 6 in a row;
- a gate that oversubscribes the machine by itself: not again until the inputs change or a day passes.

When the operator has fixed what failed (a full disk, a broken tool, a flaky test re-run), the box should run the commit again now, and only on the operator's word.

The run ledger can't carry that word. It lives in the clone (#279), which every run of the box can write, so a request there could be forged by a pull request's gate.

## Decision

1. **`kiln retry --box NAME --sha <full commit id> [--reason text]`**, run as the operator, writes one request file into the box's **retry directory**.
   - The request names one repository (the box's) and one full commit id (40 or 64 hex digits), with a reason, the time, and a random id.
   - The file name is `<id>.json`. It is written 0600 (0644 for a box on its own user, which must read it) and created exclusively.
2. **The retry directory** is one only the operator can write. The box reads it but never creates, changes or widens it:
   - **A box on its own user (ADR 0015, 0017):** `/Library/Kiln/retry` on macOS, `/var/lib/kiln/retry` on Linux.
     - The install's root script makes it: owned by the operator, 0755, under root-owned ancestors.
     - The box's unit names it (`KILN_RETRY_DIR`), and the operator's uid (`KILN_RETRY_UID`).
   - **A box running as the operator:** `<user config dir>/kiln/retry`, owned by the box's own uid, which is the operator's.
     - `kiln retry` makes it, 0700.
3. **The box trusts a request only when all of these hold:**
   - The directory is a directory (not a link), owned by `KILN_RETRY_UID`, and not group- or world-writable.
   - Every ancestor of the directory, links resolved first, is owned by root or that uid, and is either not group- or world-writable, or root's and sticky.
   - The file is opened without following a link (`O_NOFOLLOW`) and checked on that descriptor: a regular file with one link, owned by `KILN_RETRY_UID`, not group- or world-writable, and at most 4 KiB.
   - Its JSON has exactly the fields above. The repository is the box's own, and the commit id is full.
   - It was requested within the last 7 days, and not in the future.

   Anything else is skipped and logged, never acted on.
4. **What a request does:** it retries a failure, and nothing else (#322 review). A request names a commit, and one commit can be several of the tick's jobs, one per ref: a release tag usually sits on the tracked branch's head. Before any job runs, the box looks at every job of the tick with the request's commit:
   - **The request goes to a job whose latest run on its own ref failed** (in backoff, settled, stopped, exhausted, waiting to republish, or due its retry now). That job runs now instead of waiting.
   - **If several did, the first in the tick's job order takes it:** the tracked branch, then tags, then pull requests. The others keep waiting for their own scheduled retry. To retry a second failed ref of the same commit now, write a second request: several requests for one commit go to its failed jobs one each, oldest request first, in the same tick. No `--ref` is needed for that, so a request carries none.
   - **A ref whose latest run succeeded is not run again, and doesn't use the request up:** nothing is published twice (no second image digest under a version tag, no second signature or provenance, no move of `:latest`). A succeeded main beside a failed tag leaves the request to the tag.
   - **Only when no job with the commit failed** is the request used up, and the box logs once "the commit has no failed run to retry on any ref this box builds it as". A commit that never ran is treated the same way: it runs as usual.
   - **A claimed request is used up when its run starts.** If the run is deferred (no build slot, machine load, docker), the request stays for the next tick, where it is decided again the same way.
   - **So a request only moves forward a retry the box would make anyway.** If the failed run had published some artifacts before failing, the requested run does what the scheduled retry does: it publishes every artifact again from the first (`publishAll`).
   - **It overrides only when.** The job still goes through everything:
     - the queue and the machine's load;
     - docker;
     - whether the pull request's head moved;
     - the tool, git and process guards;
     - and the engine, which applies every isolation rule as for any run.
   - **It cannot add work the box wouldn't do:** a commit the box doesn't watch as a head (a fork's head not yet approved, a closed pull request, any other commit) is not built. The request waits for that until it expires.
   - **A requested run skips no gate:** no provenance skip, no tree or merge-result reuse, no republish. The gate runs again.
   - **The run records it:** trigger `requested`, and the request's id, reason, time and the uid that owns the file (read from the file, not from what it claims).
5. **Used once.** Once a run starts for a request, its id is recorded as consumed in the box's state, and the request is never acted on again. A request the run never reached (no slot, machine loaded) stays pending for the next tick. Requests older than 7 days are ignored.
6. **No agent can trigger it.** `kiln retry` has no MCP tool. It is exempt in the parity table, and a test checks that no tool runs it.

## What it holds, and what it does not

- **On a box with its own user**, only the operator's uid can write the directory, so only the operator can make the box re-run a commit.
- **On a box that still runs as the operator**, a gate runs as that same uid. It could write a request too, or delete the consumed-id record. What it gains is an earlier retry of a commit whose latest run failed, which the box would retry anyway, through every check, and nothing else: no run of a commit that succeeded, so nothing published twice; no skipped gate, no fork approval, no other commit, no credential. That's availability (a run moved earlier), the same class as B2-D1.
- **The reason is free text a gate may have written** on such a box. `kiln retry` refuses one that is not a single line of at most 200 characters without control characters, and the box reads any reason as such a line, replacing every control or format character (terminal escapes, newlines, bidi overrides). No check or attestation carries it; `kiln status` shows it only in `--json`, escaped.
- **A request that can't be used up** (its record unwritable, which a run of the box can cause) is logged and not acted on, and the tick goes on.
- **The consumed-id record** is in the box's state, which a run of the box can write (as #279 found for the ledger). Deleting it makes a request act once more, within its 7 days, and only on a commit whose latest run failed: again an earlier retry and nothing else.

## Options considered

- **B. GitHub-native re-run** (`check_run.rerequested` through kilnd): needs kilnd and a GitHub App, and a polling box doesn't see it. Later, for kilnd.
- **C. A signed request**, verified against a key pinned at install: needs key pinning and rotation, to solve what the directory's owner already solves once boxes have their own users.

## Consequences

- A box with no `KILN_RETRY_DIR` reads the default directory only when it runs as a login account (uid 500 and up on macOS, 1000 and up on Linux), which means as the operator. A box user's box installed before this reads none: its own runs could write a default directory under its home.
- New unit variables `KILN_RETRY_DIR` and `KILN_RETRY_UID` for `--user` boxes. A box installed before this has neither, and on its own user reads no requests until it is installed again. `kiln retry` says so, rather than writing a request nobody reads.
- The threat model gains a row for forging a retry request.

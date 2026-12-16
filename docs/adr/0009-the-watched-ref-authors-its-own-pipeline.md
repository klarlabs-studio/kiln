# ADR 0009: A trusted push to the watched ref runs that commit's pipeline

- Status: proposed (2026-12-16)
- Deciders: owner
- Issue: #218. Amends [ADR 0005](0005-the-box-checkout-authors-the-pipeline.md).

## Context

ADR 0005 made the box's checkout the author of `.kiln.yaml`, on the reasoning
that "a pull request merged to main does change the checkout's file at the
next fetch". It does not. `kiln watch` fetches into the checkout's remote
refs and builds from worktrees; nothing ever moves the checkout's `HEAD` or
its working tree. On 2026-12-16 every box's checkout was behind its `main`,
netrun's by 144 commits. lexora merged a `.kiln.yaml` that adds a
`prove.setup`; every later run of lexora's `main` exited 78 because the box
was still running the checkout's older file, which had none. Nothing in the
box log said so.

A second, smaller problem: the pipeline was read once, when the process
started. A `kiln watch --once` that waits about 13 minutes for a build slot
runs whatever the checkout held when it started, even if the operator
fast-forwarded the checkout in the meantime (#218, run-20261216T201708Z).

## What the trust boundary actually is

ADR 0005 is right that a commit which is only being *built* must not choose
its own rules: a pull request head, a pushed side branch, a tag. Its
argument does not reach the watched ref itself. Whoever can put a commit on
the watched ref is, by ADR 0005's own premise, who authors the checkout's
pipeline: the box exists to follow that branch, and a checkout that is kept
current holds exactly that commit's `.kiln.yaml`. Reading the file from the
commit on the watched ref gives nobody a power they lacked. It only removes
the lag.

## Options

1. **Fast-forward the box checkout** before each run, when its tree is clean
   and the move is a fast-forward. It fixes the lag, but kiln then writes to
   a directory the operator owns and edits by hand, on every tick, and a
   checkout with a local change silently stops following `main` again (it
   would only log). It also does nothing for the second problem by itself.
2. **Read the pipeline of a trusted push on the watched ref from that
   commit**, keep the checkout for every other run, and read whichever file
   governs when the run starts.
3. Leave it to the operator, with only a warning.

## Decision

Option 2, as the new default; option 1 is not taken.

- **Which runs:** a `push` event, not from a fork, whose ref is the watched
  ref (`refs/heads/<watch.ref>`, default `main`), *and* whose commit is
  contained in the remote-tracking ref `refs/remotes/<watch.remote>/<watch.ref>`
  as last fetched. The second check means a caller cannot obtain the commit's
  pipeline by asserting the ref: the commit has to be on the branch. A commit
  that is not, or a ref kiln cannot read, runs the checkout's pipeline, with
  a warning.
- **Which file says what the watched ref is:** the box checkout's, never the
  commit's. Otherwise a commit could name its own branch the watched one.
- **Pull requests, forks, tags, other branches:** the checkout's pipeline, as
  before. A tag is not the watched ref; a release whose pipeline should
  differ is built under the checkout's rules, as ADR 0005 decided.
- **A commit with no `.kiln.yaml`** runs the checkout's file: the repository
  does not version its pipeline, so the box's file is the authority, as it
  would be for a box-local pipeline. A commit whose file is malformed fails
  its run: it is the authoritative file and it is broken, and running older
  rules would hide that.
- **Read at run start:** the checkout's `.kiln.yaml` (or the file given with
  `--pipeline`) is read when the engine starts the run, not when the process
  starts. Discovery and admission still use the copy read at process start:
  they decide what to queue, not how to build it.
- **Every run says which pipeline governed it:** one log line, `pipeline`,
  with `from` set to `commit <sha>` or `box checkout at <sha>`, and `why`.
- **A lagging checkout is reported:** every run whose checkout `HEAD` is
  behind the watched ref logs a warning with the count, since the watch
  settings and every non-watched-ref run still come from it.
- **Opting out:** `KILN_PIPELINE_FROM=operator` pins every run to the
  checkout, ADR 0005's old default, for a box whose operator keeps a
  deliberately different pipeline there. Naming a file with `--pipeline`
  does the same: the operator named the file. `KILN_PIPELINE_FROM=commit`
  keeps ADR 0005's meaning (every non-fork run follows its commit, a missing
  file fails the run).

## Why not fast-forward the checkout

Moving the checkout is safe only when its tree is clean and the move is a
fast-forward, and those are exactly the conditions under which it is also
unnecessary: the commit's file and the file a fast-forward would produce
are the same bytes. Where it would differ, a dirty or diverged checkout,
it must refuse. So it buys nothing option 2 does not, at the cost of kiln
writing to the operator's working copy on every tick. Kiln does not mutate
box checkouts; the lag warning tells the operator when to.

## Consequences

- A `.kiln.yaml` merged to the watched ref governs the next push run of that
  ref, without anyone pulling. This changes behaviour on every box whose
  checkout lags (all of them on 2026-12-16) and that is the point. A box
  whose operator relies on a checkout file that differs from `main`'s must
  set `KILN_PIPELINE_FROM=operator`.
- Pull requests still run the checkout's pipeline, so a pull request whose
  new setup step is needed to pass can only pass once the checkout catches
  up. The lag warning names this. Reading their pipeline from the watched
  ref's tip instead of the checkout would close that gap by the same trust
  argument; it is left for a follow-up, so this change moves only the runs
  of the watched ref itself.
- The pipeline source is in the box log, not yet in the run record or the
  provenance (as in ADR 0005).

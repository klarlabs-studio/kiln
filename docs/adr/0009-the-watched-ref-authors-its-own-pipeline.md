# ADR 0009: A trusted push to the watched ref runs that commit's pipeline

- Status: proposed (2026-12-16)
- Deciders: owner
- Issue: #218. Amends [ADR 0005](0005-the-box-checkout-authors-the-pipeline.md).
- Amended 2026-12-25 (decided by the owner, #374): a release runs its own
  commit's pipeline, or does not run. See "Amendment: releases".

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
  on the first-parent history of the remote-tracking ref
  `refs/remotes/<watch.remote>/<watch.ref>` as last fetched, within its last
  1000 commits. The second check means a caller cannot obtain the commit's
  pipeline by asserting the ref: the branch itself must have been moved to
  that commit. First-parent, not ancestry: a merge brings in every commit of
  its side branch as an ancestor, a fork's intermediate commits included,
  and one of those, reverted before the merge, could carry any
  `.kiln.yaml`. A commit that is not on it, or a ref kiln cannot read, runs
  the checkout's pipeline, with a warning.
- **The `watch:` block is always the checkout's,** never the commit's, even
  in a run the commit's pipeline governs. Otherwise a commit could name its
  own branch the watched one, choose the remote its provenance note is
  confirmed on (and so leave it local), or move what the propose guard
  protects. The engine replaces the governing pipeline's `watch:` with the
  checkout's. Discovery and admission read the copy loaded at process start;
  a run whose checkout's `watch:` no longer matches that copy logs both.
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
  A checkout file with uncommitted or untracked edits is `box checkout at
  <sha>+dirty`, since it is not the file at that commit; a file named with
  `--pipeline` is `box checkout`, with no commit.
- **A lagging checkout is reported:** every run whose checkout `HEAD` is
  behind the watched ref logs a warning with the count, since the watch
  settings and every non-watched-ref run still come from it.
- **Opting out:** `KILN_PIPELINE_FROM=operator` pins every run to the
  checkout, ADR 0005's old default, for a box whose operator keeps a
  deliberately different pipeline there. Naming a file with `--pipeline`
  does the same, because the operator named the file, with one exception:
  `KILN_PIPELINE_FROM=commit` still wins over it, as it did before, since
  that box opted in to commit pipelines outright. `KILN_PIPELINE_FROM=commit`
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
- **Branch protection on the watched ref is now the trust boundary** for
  the pipeline a push to it runs: which services start, which tasks run,
  and where the box's signing key publishes, all with the box's secrets.
  Anyone who can push to that branch directly, or merge to it, chooses
  those. Before, they also could in principle (the checkout would follow
  the branch if anyone pulled), but in practice the lag hid it. A box whose
  watched ref is not protected should set `KILN_PIPELINE_FROM=operator`.
- **Known limit, not fixed here:**
  [#220](https://github.com/klarlabs-studio/kiln/issues/220). The
  first-parent check reads `refs/remotes/...` in the shared clone, whose
  `.git` an untrusted run can write. An untrusted run that rewrote the
  remote-tracking ref could make a later push claim pass, as it can for
  the push claims #220 is about; the fix belongs there, for all of them.
- The pipeline source is in the box log, not yet in the run record or the
  provenance (as in ADR 0005).

## Amendment: releases (2026-12-25, decided by the owner)

Issue: [#374](https://github.com/klarlabs-studio/kiln/issues/374), point 1.

A tag run used the checkout's `.kiln.yaml` (above: "A tag is not the
watched ref"). On a checkout behind the tag, that published part of a
release from a plan the tagged commit no longer matched, and the rest of
the plan could not be built.

**Decision.** A release (a `tag` event) uses the build plan from its own
commit, and only when that commit is on the first-parent history of the
watched branch **at the remote**: the branch as the remote reports it when
the release starts, not the remote-tracking ref in the shared clone (which
an untrusted run can write, #220). The same 1000-commit bound applies.

When that cannot be established, there is **no release**: kiln refuses the
run before anything is built or published, and says why. There is no
fallback to the checkout's plan. That covers:

- the tagged commit is not on the branch's first-parent history, including
  a tag on a side branch that was later merged (its commits are ancestors,
  not first-parent);
- the remote cannot be reached, or does not report the branch;
- the branch at the remote no longer holds the commit (it was moved or
  rewritten since the tag).

A branch that moved on past the tagged commit still holds it on its
first-parent history; that release runs.

The commit's plan governs the whole run. The checkout's plan is not read
for it, so a checkout plan that differs changes nothing, and the run log
names the source as for a push (`pipeline from=commit <sha>`). The
`watch:` block stays the checkout's, as above. A tagged commit with no
`.kiln.yaml` is refused too: a release must name what it builds.

**Consequences.**

- A release no longer depends on whether the box checkout was pulled.
- A release can no longer be cut from a commit that never reached the
  watched branch. Such a tag is refused, by name; to release it, merge it
  first and tag the merge.
- A release needs the remote at its start. A box that cannot reach it
  releases nothing until it can; it never builds from older rules instead.
- **The operator's pin still holds for tags** (decided 2026-12-25):
  `KILN_PIPELINE_FROM=operator`, or a file named with `--pipeline`, builds a
  tag with the operator's own plan, because the operator owns the box and
  asked for it. The rule above is the default, not a lock. Such a release
  says so plainly: a warning in the run log, and the run's record (its
  `pipeline` entry, `operator: true`) names the folder or file the plan was
  read from and the checkout's commit. The risk is the operator's to carry,
  and the docs name it: a folder that was not pulled builds an old plan.
- Not part of 0.15.1.

# ADR 0005: The box's checkout authors the pipeline; the commit only by opt-in

- Status: accepted (2026-12-10); amended by [ADR 0009](0009-the-watched-ref-authors-its-own-pipeline.md): a trusted push to the watched ref runs its own commit's pipeline
- Deciders: owner

## Context

A run has two inputs that look alike and are not: the **source** being built
(the commit), and the **policy** for building it (`.kiln.yaml`: routing,
services, tasks, publish targets). kiln reads `.kiln.yaml` from the box's
checkout, the directory the operator pointed the box at, not from the commit.
The 0.6.0 audit (H2, #65) found that the docs and comments did not say so, and
in places implied the opposite.

Which one is right depends on who can change it. A pull request merged to
main does change the checkout's file at the next fetch. But a commit that is
only being *built* can't: a pull request head, a branch someone pushed, a tag.
If the commit authored the pipeline, any of those could choose, for its own
run, which services start, which tasks run, and where the box's signing key
publishes.

The isolation policy (event × fork) still decides secrets, publish and skip,
so a commit's pipeline cannot grant a fork more than the policy allows. It can
still point a trusted run's authority somewhere else, for example by publishing
a push to a different image name, signed by the box.

## Options

1. **The checkout always.** Safe, but a repository that wants its pipeline
   versioned with its code (one `.kiln.yaml` per release branch, say) cannot
   have it.
2. **The commit always.** The pipeline then travels with the code. Every
   trusted run also follows rules its author wrote, which on a box with
   collaborators is a change of trust boundary nobody chose.
3. **The checkout by default; the commit by explicit, per-box opt-in.**

## Decision

Option 3.

- **Default:** the box's checkout authors `.kiln.yaml`, as today. A box that
  says nothing changes nothing.
- **Opt-in:** `KILN_PIPELINE_FROM=commit`, in the box's environment, which
  `kiln box install` carries into the unit. It is never a pipeline field, so a
  pipeline cannot switch on its own authority.
- **Forks never author:** even opted in, a pull request from a fork runs the
  checkout's pipeline.
- **Loud:** an opted-in box logs a warning at every boot and on every run that
  follows a commit's pipeline. A run whose commit has no readable `.kiln.yaml`
  fails, and does not fall back to the checkout's file; the box's file is
  exactly what the operator opted out of.
- **Scope:** only the run (prove, publish, tasks, services) follows the
  commit. What the box watches, and when schedules fire, stays the
  checkout's: those are decisions about the box.

## Consequences

- No behaviour change for any existing box.
- An opted-in box gives everyone who can push a branch, or open a same-repo
  pull request, the power to choose that run's publish targets under the box's
  key. The operator accepts that by setting the variable, and the box's log
  says so each time.
- Which pipeline governed a run is visible in the box log, not yet in the run
  record or the provenance. Recording it there is a follow-up, if verifiers
  need it.

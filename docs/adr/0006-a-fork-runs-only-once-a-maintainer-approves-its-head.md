# ADR 0006: A fork's pull request runs only once a maintainer approves its head

- Status: accepted (2026-12-11)
- Deciders: owner
- Issue: #140 (threat model, rank 1)

## Context

`kiln watch` proved every open pull request, forks included, with no approval
step. The isolation policy withholds the operator's *environment* from a fork:
no secrets, no publish, no provenance skip. It does not withhold the box's
*files*. A fork's gate runs as the box's own user. On a public repository
anyone can open a pull request whose tests read the GitHub App key, a keyed
cosign key or `~/.docker/config.json`. Containment (Landlock, split 7 of #66)
is Linux-only, and the boxes run on macOS.

## Options

1. **Build every fork, as before.** Safe only with containment, which most
   boxes do not have.
2. **Never build forks.** Safe, but a project that takes outside contributions
   loses its gate on them.
3. **Build a fork once a maintainer approved it.** The question is what counts
   as an approval, and for which code.

## Decision

Option 3, as `watch.forks` in `.kiln.yaml` (the box checkout's, ADR 0005):

- **`approved`** (the default): a fork's head is built only when a pull
  request review with state `APPROVED`, whose `commit_id` is exactly that head,
  exists from a reviewer whose `author_association` is `OWNER`, `MEMBER` or
  `COLLABORATOR`. GitHub refuses an author's review of their own pull
  request. Every new push needs a new approval.
- **`all`**: every fork is built without approval, as before. `kiln doctor`
  warns.
- **`off`**: forks are never built.

Anything that cannot answer the question admits nothing: no token, an API
error, a forge without the approval check. An approved fork still runs as a
fork. Approval admits the code to the box; it does not give it the operator's
credentials.

The issue proposed a maintainer-applied label instead. A label is not bound to
a commit, so "applied after the last push" would have to be decided by
comparing timestamps. A review names the commit it approved, so the binding is
exact.

## Consequences

- Fork pull requests wait until a maintainer approves them. The box logs how
  many it is holding and what to do.
- A box without a GitHub credential builds no pull request it cannot
  identify. Unknown pull requests may be forks, so they wait too.
- Same-repo pull requests are unaffected: their authors already have write
  access.
- A neutral `Kiln / Prove` check on a held pull request would tell its author
  why nothing ran. It is not part of this change; for now the box log says it.

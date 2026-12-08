# ADR 0002: RollOps registers what it can verify; kiln holds no RollOps credential

- Status: accepted (2026-12-07): option B. Proposed the same day under
  priority 4; the owner decided, because the boundary between kiln and RollOps
  is the question.
- Deciders: owner

## Context

Since RollOps v1, a `DesiredRelease` watch proposes a new image only once the
artifact is registered in the RollOps catalog (immutable digest, `app` role,
same OCI repository) and a release for it exists in the project. A newer tag on
its own reports `awaiting-release` (rollops `docs/image-automation.md`). On
2026-12-06 kiln built and signed vorhut v2.2.69 and nothing moved until a
person with admin credentials registered the artifact and created the release
by hand. That step follows every build.

What the catalog API asks for, read from rollops `bee7707` and exercised
against a local in-process instance (`examples/chain/chain.sh`):

- `POST /v1/projects/{id}/artifacts` (`RegisterArtifactRequest`): kind
  `ARTIFACT_KIND_OCI_IMAGE`, the digest, a locator **pinned by that digest**,
  optionally a provenance document reference (kind `provenance`). Replays by
  digest.
- `POST /v1/projects/{id}/releases` (`CreateReleaseRequest`): a version unique
  in the project, `source` (repository **required**, revision, ref), and the
  artifact under role `app`. Replays by idempotency key.
- **Both require `catalog.manage`, unscoped.** The same permission creates
  projects and environments, and environments define deploy targets. RollOps
  has no permission that can register an artifact and nothing else.

Found on the way, each a precondition for any automated handoff:

1. RollOps' apply-time `cosign verify` takes one key and no trusted root. It
   cannot verify an artifact signed into a private transparency log, nor an
   artifact key mid-rotation (ADR 0001).
2. kiln's provenance names the source repository only when it knows the GitHub
   slug. A box on a non-GitHub remote produces provenance a RollOps release
   cannot be created from ("invalid request fields").
3. RollOps' validation errors say "invalid request fields" without naming the
   field; finding the cause meant reading its source.

## Options

**A. kiln pushes.** After signing, kiln registers the artifact and creates the
release, with a credential on the box (the strategy's candidate).
- Needs a new RollOps permission, say `catalog.publish`, scoped to a project,
  allowing exactly those two calls. Without it the box holds an
  admin-equivalent catalog credential, which is what the strategy rules out.
- kiln grows a RollOps client, an endpoint, a token, a repository-to-project
  mapping and a fourth failure mode: signed and published but not registered.
  It needs a check of its own and a retry, on a phase that today cannot fail
  after the push.
- The boundary moves: kiln writes to the CD system. "Kiln never applies" still
  holds; "the interface is a signed digest in a registry and nothing else"
  (`docs/rollops-handoff.md`) no longer does.

**B. RollOps registers what it verifies** (recommended). RollOps' image watch,
on finding a new digest in an allowed repository, runs the artifact gate it
already runs at apply time — signature, provenance from an allowed builder,
the source gate's signed verdict, the commit join — and only if it holds,
registers the artifact and creates the release from the **verified**
provenance: version from the tag (semver) or `sha-<short>`, source from the
provenance's repository, commit and ref, idempotency key from the digest.
- No credential on the build box. The interface stays a signed digest in a
  registry.
- The registrar is the verifier, so an artifact that would fail at apply never
  enters the catalog, and a refusal names the link that broke before anybody
  plans a deploy.
- The release's source comes from a signed statement, not from whoever made
  the call. Under A, a stolen box credential could register any digest with
  any source; under B it can register nothing.
- Cost: a RollOps feature. The verification it needs exists; the watch, the
  mapping and the two catalog writes are new, under RollOps' own identity.

**C. Keep the manual step, make it cheaper.** kiln prints the two request
bodies and an admin runs `rollops artifact register` and `release create`.
Rejected: it is still a person with admin rights after every build, which is
the problem.

## Decision

B. `examples/chain/chain.sh` demonstrates it end to end against a local RollOps
with a script standing in for the watch: it verifies with `kiln verify --policy
--json` and registers only on a complete chain, reading the release's source
from the verified report. It registers the kiln-built image and refuses an
image signed with the same key from a commit warden never gated ("source gate:
this artifact carries no source summary").

What each side has to change:

| Side | Change | For |
|---|---|---|
| RollOps | verify-then-register in the image watch (B itself) | 0 manual steps |
| RollOps | `ROLLOPS_COSIGN_TRUSTED_ROOT` (private log) and a key list | finding 1; ADR 0001 |
| RollOps | validation errors that name the field | finding 3 |
| kiln | record the source repository for any remote, not only GitHub (done with the acceptance: `gitcli.SourceURI`, credentials stripped; a local path still records none) | finding 2 |
| kiln | `kiln verify --json` reports `sourceRepository` and `sourceRef` (done in this change) | the registrar's input |

If the owner prefers A, the RollOps prerequisite is the scoped `catalog.publish`
permission; the kiln side would then be a client behind operator environment
(never `.kiln.yaml`, which a commit controls), its own `Kiln / Handoff` check,
and the registrar mapping above.

## Consequences

- With B, kiln has no RollOps client and gets none. The handoff contract is
  what kiln already guarantees, plus the repository field (finding 2).
- RollOps owns registration and its failure modes, and has to report them: an
  artifact that fails verification should be visible as refused with a reason,
  not merely absent from the catalog.
- The priority 4 exit "a kiln build reaches a RollOps proposal with 0 manual
  registration steps and no admin credential on the box" is reachable only with
  the RollOps change.

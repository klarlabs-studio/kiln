# Onboarding measurement, 2026-12-07 (priority 2)

Two targets from `docs/strategy.md`: a fresh private Go service to a green
`Kiln / Prove` on a pull request, and a containerized app (Node, Dockerfile,
a Postgres service) to a signed, attested image.

## Result

| Target | Outcome reached | Runs | Times (s) | Median | Strategy target |
|---|---|---|---|---|---|
| Go, real private GitHub repo | `Kiln / Prove: success` on a real PR | 3 | 32, 32, 31 | **32 s** | ≤ 15 min |
| Go, local bare remote | green prove of the PR branch | 3 | 16, 17, 17 | 17 s | — |
| Container, local registry + private Rekor | image signed, SLSA provenance attached, both verified by cosign | 3 | 14, 13, 13 | **13 s** | ≤ 30 min |

These are **machine times of the documented commands**, run by a script. They
are not the time a person needs to read the README and decide what to type;
that is what the external trial (priority 5) measures. The first, unscripted
runs, in which the friction below was hit and diagnosed, took 102 s (Go,
local) and 145 s (container) of command time plus reading.

PRs on GitHub (private, throwaway, safe to delete):
`felixgeelhaar/kiln-onboarding-go-{2,3,4}` PR #1 (`-go` itself holds the
failed run that found the exit-4 defect).

## Reproduce

```sh
go build -o /tmp/kiln ./cmd/kiln
scripts/local-sigstore.sh start /tmp/sigstore        # private Rekor v2 + registry on loopback
KILN=/tmp/kiln scripts/onboarding-measure.sh go /tmp/m/go
KILN=/tmp/kiln SIGSTORE_DIR=/tmp/sigstore scripts/onboarding-measure.sh container /tmp/m/ctr
gh repo create you/empty --private && \
  GITHUB_REPO=you/empty KILN=/tmp/kiln scripts/onboarding-measure.sh go /tmp/m/gh
scripts/local-sigstore.sh stop /tmp/sigstore
```

Each step's output is in `OUT/steps/`, the timings in `OUT/result`, the tool
versions in `OUT/versions`.

## Machine and versions

Apple M5, 24 GiB, macOS 27.0.1 (26A434). kiln built from this branch on
e18a965, warden v0.47.1, cosign v3.1.4, docker 29.10.1 (Docker Desktop),
go 1.27.4, node v26.13.1, rekor-tiles v2.4.9 (POSIX backend).

## Method, and where it differs from the plan

The plan asks for a clean macOS user account with only Homebrew. Not done:
creating a user account is outside what this session may do. Instead every run
starts from an **empty `HOME`**: no git identity, no warden key, no cosign
key, no kiln ledger, no `GITHUB_TOKEN` and no `KILN_*`/`COSIGN_*` variables
from the operator. What that does not reproduce:

- **Docker images were warm** (`node:22-alpine`, `postgres:16-alpine`). A
  clean machine also pulls them; add the pull time of those two images.
- **Homebrew installs were not timed** (kiln, warden, cosign were already
  installed). `brew install --cask kiln warden` and `brew install cosign`.
- **`kiln login` was not run**: it writes to the login keychain, which is the
  same keychain the running boxes on this machine read. The GitHub runs pass
  the token as `GITHUB_TOKEN` instead.
- **`kiln box install` was not run**: it registers a launchd job under
  `de.klarlabs.kiln.*`, which this session must not touch. The runs call
  `kiln run`, which is what a tick executes. So the 7-day unattended exit
  criterion was **not started** (see open decisions).
- **No signature reached the public transparency log.** The container target
  signs into a private Rekor (`scripts/local-sigstore.sh`), using the
  `KILN_COSIGN_SIGNING_CONFIG`/`KILN_COSIGN_TRUSTED_ROOT` support this branch
  adds. A newcomer following the README signs into the public log; the time
  difference is one HTTPS round trip per signature.
- **The developer's own pre-push hook** runs the same gate locally, so the
  container developer also needs a database: the script starts one on port
  55432, as a developer would.
- **A stored git credential.** A same-repository PR's gate runs with
  `GH_TOKEN` and `SSH_AUTH_SOCK` scrubbed, and warden still pushes its note.
  The GitHub runs use a 0600 `credential-store` file in the throwaway HOME,
  removed on exit. A box with an SSH key behind an agent would fail that push;
  see open questions.

## Friction hit, in order

"Named its fix" means the message itself told the reader what to change.

| # | Target | What happened | Named its fix? | Now |
|---|---|---|---|---|
| 1 | Go | `kiln init` then `kiln run` with no `.warden.yaml`: warden ran only its credential scan, **`Kiln / Prove` went green with no tests run**; `kiln doctor` said ok | no error at all | `kiln doctor` warns and names `warden init`; `kiln init`'s next step is `warden init` |
| 2 | Go | `kiln init` said "write .warden.yaml" without saying how | no | names `warden init` |
| 3 | Go | `.kiln/` (ledger, lock) showed up as untracked; `git add -A` commits it | no error | `kiln init` adds `/.kiln/` to `.gitignore` |
| 4 | Go | warden's generated lint (`test -z "$(gofmt -l .)"`) fails printing nothing: "lint exited 1 and printed nothing" | partly (says to run it by hand) | warden-side, not changed here |
| 5 | Container | `kiln init` could not read an image name from a local remote | yes ("set image: yourself") | unchanged; with a GitHub remote it reads `ghcr.io/owner/name` |
| 6 | Container | gate "could not run": no `node_modules` in kiln's fresh worktree. warden said `fix: npm ci`; kiln did not say that in kiln this is `prove.setup` | partly | `kiln init` writes `prove.setup` from the lockfile; the error names `prove.setup` |
| 7 | Container | the `services` example from `docs/configuration.md` (`POSTGRES_PASSWORD: test`) failed the gate: `warden init`'s nox step flags it as a hardcoded password | no | example uses `POSTGRES_HOST_AUTH_METHOD: trust`, with the reason |
| 8 | Container | `kiln verify` cannot check a signature in a private log: `not enough verified log entries: 0 < 1` | no | **priority 3** (`--trusted-root`) |
| 9 | Go, GitHub | warden exits **4** when the gate passed but the note was not published; kiln read 4 as "warden gate failed": a commit failure, retried daily | no (wrong claim) | fixed; see below |
| 10 | both | `kiln box install` writes only `PATH` into the unit, so a box signs keyless (a browser prompt on a box) and never skips. Found in the code and in this machine's eight box plists, every one hand-edited to add `KILN_COSIGN_KEY` and the GitHub App | no, it would hang | `box install` carries kiln's non-secret settings and lists them |

Errors whose message named the fix: **1 of 6 fully, 2 partly** (rows 4–9,
the ones that produced a message). After this branch, in kiln's own messages:
rows 6 and 9 name it or are gone, row 7 no longer happens, row 8 waits on
priority 3, row 4 is warden's.

### Row 9 in detail

warden 0.33.1 (CHANGELOG: "exit code 4 marks incomplete publication") exits 4
whenever its note could not be published, **including in a repository with no
remote at all**. Reproduced with real warden v0.47.1:

```
git init; warden init; git commit …; kiln run --sha HEAD --event push --ref refs/heads/main
  base e18a965: phase failed, "warden gate failed: … exit 4", exit 2
  this branch:  phase succeeded, exit 0
```

So the README's step 2 on a fresh repository went red, a same-repo pull
request whose note push failed was charged to the commit, and a fork's gate,
which has nothing to push with, could not pass. Kiln now treats 4 as a passed
gate and applies the #79 check: no remote, or a fork, passes; a remote
without the note fails as "provenance not published", on the box's backoff.
Tests: `engine/publication_test.go` `TestAGatePassedButUnpublishedIsNotAGateFailure`,
`prove/prove_test.go` `TestAPassingGateWhoseNoteWasNotPublishedIsSaidSo`.

## Exit criteria

| Criterion | Status |
|---|---|
| Green `Kiln / Prove` on a PR ≤ 15 min (Go), median of 3 | **met for machine time** (32 s); human time unmeasured (priority 5) |
| Signed, attested image ≤ 30 min (container), median of 3 | **met for machine time** (13 s, warm images, private log) |
| 0 kiln source edits, 0 undocumented steps | 0 source edits on the scripted path; 2 documented hand edits for the container (image name from a local remote, the database service) |
| Every error names its fix (100%) | **not met**: 1 of 6 before; rows 4 (warden) and 8 (priority 3) still do not |
| 7-day box, 0 manual interventions | **not started**: needs a launchd box, an owner decision |
| Clean macOS account | **not done**: fresh `HOME` instead |

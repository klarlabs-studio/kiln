# Kiln strategy

*Written 2026-12-06. Short on purpose: positioning, priorities, where the
evidence stands, and what "done" means for each priority. Revisit after
priority 5.*

## Position

**Build on your own hardware. Ship artifacts you can prove.**

Kiln is infrastructure in the Warden → Kiln → RollOps chain: warden gates and
signs the commit, kiln builds and signs the artifact and carries warden's
verdict onto it, RollOps deploys only digests it can verify. RollOps v1 has
shipped; kiln is the link that has to be boringly reliable for the chain to
mean anything. Kiln is not a commercialization priority ahead of Nox and
TokenOps.

Not in scope yet: a dashboard, a general-purpose pipeline engine, a hosted
build fleet. `competitive.md` explains why kiln does not compete on "runs a
build in a container".

## Priorities, in order

1. **Reliable unattended builds, transparent recovery.** A box left alone must
   end every job in a definite state that says why, and recover on its own
   where it can. Started with #79 (below).
2. **Onboarding simplicity**, proven on a fresh private Go service and a
   containerized app.
3. **`kiln verify` as the way in**, including for teams that build elsewhere.
4. **The chain, demonstrated**: a reproducible Warden → Kiln → RollOps example
   with independently verifiable results and measured setup time.
5. **Three external developers** validate before any feature expansion.

## Priority 1: where unattended builds stand

**#79, fixed on `fix/79-stalled-check`.** warden `run pre-push --attest-only`
exits 0 when its notes push fails, and posts `warden/gate` only from a run in
which it published the note. Kiln took exit 0 as a finished prove, recorded the
run as built, and every later tick logged "already built". Now a trusted run
counts only once the remote holds the note (read from the remote, not from
warden's account). Otherwise `Kiln / Prove` fails with the reason, nothing is
published, the box retries on its backoff, and the retry re-proves so warden
publishes and posts its own status. Evidence:
`internal/application/watch/publication_test.go` (the stall across four ticks),
`internal/interfaces/cli/cli_test.go` `TestWatchOnceFailsAPassingGateWhoseNoteStayedOnTheBox`
(real git, real boot), `internal/infrastructure/provenance/notes_test.go`
(remote-note check against real repositories). With the confirmation disabled,
the same tests reproduce #79: tick 1 records success.

Review of the neighbouring unattended paths for the same class of defect
(a job left without a definite, visible state):

| # | Path | Finding | Evidence | Status |
|---|---|---|---|---|
| 1 | Note publication | #79 | above | **fixed** |
| 2 | Box restarts / dead boxes | 7 of 8 boxes on this machine have not built anything for days. Their working directory is no longer a git repository; launchd starts them every 30 minutes, each start writes one untimestamped boot error and exits. Nothing surfaces it: no check, no alert, no status. A PR on those repositories simply gets no Kiln check. | `~/Developer/klarlabs/boxes/{armada,dispatch,kraftsport-coach,pet-medical,skene,tokenops-team,vorhut}/.kiln/box.log`: 501–504 identical lines `… is not a git repository`; only `nox-intelligence` is alive | **missing**: liveness signal |
| 3 | Interrupted runs | The final check report uses the run's own context (`engine.go`, `doProve`/`doPublish`/`runTasks`: `e.Checks.Complete(ctx, …)`). On SIGTERM, Ctrl-C or a deadline the report fails, so `Kiln / Prove` can stay `in_progress`. The run is recorded failed (cause environment) and retried in 15 minutes, which re-posts the check, unless the box never runs again (row 2). | code reading; no test against a cancelled context | **present-unverified** |
| 4 | Slot waits | Flock-based slots cannot leak (the kernel releases them on exit) and the wait is bounded (15 min, `lock/slots.go`). The holder is named in the log. But a deferred job posts nothing to GitHub, so the pull request shows no Kiln check at all while it waits, and the box says so only in its own log. | `nox-intelligence/.kiln/box.log`: `waiting for a build slot … in use by pid 97189 (kiln run /private/tmp/rollops-live-v1-cutover/repos/tokenops-team …)` | **gap**: no queued status |
| 5 | Backoff visibility | `kiln watch` printed a commit waiting on a failure's backoff as `skip … (already built)`, which is the line that hid #79 for two days. | `cli/watch.go` before this branch | **fixed** (`wait … retrying in 15m`) |
| 6 | Duplicate notes for one commit | A developer push and a box re-prove can both attest one commit. warden refuses to pick a note on a notes-merge conflict, so publication fails on every retry until someone reconciles by hand. Kiln now fails with the reason and points to a tested runbook. | `docs/operating.md`, "Provenance not published" (commands verified against real git) | **visible, manual** |

## Competitor signals mapped to Kiln

The issues below are as reported upstream; none were reproduced here. Status
uses three values. **Proven**: an automated test in this repository exercises
the behaviour. **Present-unverified**: the code exists, but no test or field
evidence covers the failure the issue describes. **Missing**: no capability.

| Signal | Kiln capability | Status | Evidence |
|---|---|---|---|
| Woodpecker duplicate builds (woodpecker-ci/woodpecker#2888) | Every tick recomputes work and drops what a successful run covers (sha + ref); per-repository flock; machine-wide build slots | **Proven** | `watch_test.go` `TestSecondTickSkipsAnAlreadyBuiltHead`; `cli_test.go` `TestFleetSkipsABusyRepository`; `lock` tests |
| Woodpecker retry policies (#884) | Automatic backoff 15m → 1h; a failure the commit caused waits for its inputs to change (rechecked daily); a failure to publish provenance re-proves | **Proven** (not configurable per pipeline; `kiln run` is the only "retry now") | `engine/retry_test.go`; `TestAFailedRunBacksOffAndIsRetriedLater`; `engine/publication_test.go` |
| Woodpecker worker recovery (#4446) | Locks and slots released by the kernel when a process dies; abandoned worktrees reaped every tick; non-terminal ledger runs are rebuilt | **Present-unverified** for interrupted checks; **missing** for dead-box detection | Priority 1 table, rows 2–3; `worktree` reaper tests |
| Dagger cache persistence (dagger/dagger#15082) | A persistent box keeps caches by construction: kiln owns and trims a Go build cache; docker build cache is pruned by age, not wiped | **Present-unverified** (no hit-rate measurement) | `infrastructure/gocache`, `infrastructure/prune` |
| Dagger dependency reproducibility (#14462) | `prove.setup` installs each commit's own lockfile dependencies; build args restricted so the image is a function of the commit | **Present-unverified** (no bit-for-bit or digest-stability test) | `config.go` (`Prove.Setup`, build-arg rules); CHANGELOG 0.10.0 |
| GitHub cross-repository attestations (actions/attest-build-provenance#60) | Attestations live in the registry beside the image, so `kiln verify <ref>` works from anywhere, with no repository or forge account; a policy can accept builders other than kiln | **Present-unverified** (unit tests fake cosign; never run end to end from a clean machine) | `verify/verify_test.go`, `verify/policy_test.go` `TestTheSourceVerdictIsCheckedFromTheArtifactWithNoClone`, `TestAnArtifactKilnDidNotBuildVerifiesWhenThePolicyNamesItsBuilder` |
| cosign verification docs (actions/attest-build-provenance#162) | `kiln verify` wraps cosign behind a policy file and reports every link; for release tags it prints the `verify-blob-attestation` recipe | **Proven** at unit level; docs in README | `TestReportRendersEveryLink`, `TestAReleaseTagGetsTheBlobRecipe` |
| Tekton key rotation (tektoncd/chains#868) | Gate keys are lists (`KILN_TRUSTED_KEYS`, policy `source.keys`), so old and new keys can overlap. The artifact signing key is a single `KILN_COSIGN_KEY`, and verify takes one `--key` or identity | **Proven** for gate keys and, since [ADR 0001](adr/0001-artifact-key-rotation.md), for artifact keys: a verifier lists `signature.keys` | `provenance_test.go` `TestMultipleTrustedKeysArePassedAsAList`; `rotation_test.go` `TestAnyListedKeyMaySignDuringARotation`; `policy.go` |
| Tekton multi-platform image signing (#1070) | `buildx --platform a,b` push, signed by digest | **Present-unverified** (no multi-arch end-to-end; unknown whether per-platform manifests verify) | `publish.go` buildx path |
| Chainloop attestation progress (chainloop-dev/chainloop#3825) | One GitHub check per phase (`Kiln / Prove`, `Kiln / Publish`, one per task), each with a reason; `kiln status`; box log | **Proven** for checks; **gap** for deferred jobs (row 4) | engine check tests (`checks.Recording`) |
| Chainloop PR-mode attestations (#3265) | Pull requests are gated (warden note, `Kiln / Prove`) but never publish or attest an artifact, by isolation policy | **Proven** (by design); PR artifact attestation **missing** | `TestSameRepoPullRequestDoesNotPublishEither`, fork isolation tests |

What this says: kiln's evidence is strongest exactly where the competitors'
issues are about correctness under repetition (duplicates, retries). It is
weakest where the claim is "verifiable by somebody else, from somewhere else":
every verify test fakes cosign, and no test starts from a clean machine. That
gap sits under the positioning line, which is why priorities 3 and 4 come
before any new feature.

## Plan for priorities 2–5

Each priority closes on its exit criteria, not on a date. Numbers are recorded
in `docs/evidence/` (one file per run: machine, versions, timings, every error
hit and whether its message named the fix).

**2. Onboarding.** Two targets: a fresh private Go service, and a containerized
app (Node, Dockerfile, a database service). A clean macOS user account with
only Homebrew; follow the README and nothing else.
- Exit: first green `Kiln / Prove` on a pull request in **≤ 15 min** (Go) and a
  signed, attested image in **≤ 30 min** (container), median of 3 runs.
- Exit: **0** kiln source edits and **0** undocumented steps; every error
  encountered names its fix (counted, target 100%).
- Exit: a box left running for **7 days** on each target needs **0** manual
  interventions, and any failure shows a reason on the pull request.
- Status 2026-12-07: [`evidence/2026-12-07-onboarding.md`](evidence/2026-12-07-onboarding.md).
  Machine time 32 s (Go, real PR) and 13 s (container), median of 3; ten
  frictions found, eight fixed in kiln; the 7-day box and a clean macOS account
  not done.

**3. `kiln verify` as the acquisition path.** Verification must work for
somebody who has never run kiln.
- Exit: a scripted clean-machine check (container with only `kiln` and
  `cosign`) verifies a kiln-built image **10/10** times with `--policy` and no
  clone, and rejects an unsigned, a re-tagged and a wrong-builder image **10/10**.
- Exit: the same script verifies an image attested by GitHub Actions
  (`attest-build-provenance`) under a policy naming that builder.
- Exit: time from "never heard of kiln" to first `verify` verdict **≤ 5 min**
  from the README alone.
- Decide artifact-key rotation (multi-key verify) here; it is the gap a
  verifier hits first.
- Status 2026-12-07: [`evidence/2026-12-07-verify.md`](evidence/2026-12-07-verify.md).
  Clean-container verification 10/10 on every case, GitHub Actions image
  included; rotation decided in [ADR 0001](adr/0001-artifact-key-rotation.md), accepted 2026-12-07.

**4. The chain, demonstrated.** One public example repository and one script.

The chain has a manual step between kiln and RollOps today. Since RollOps v1, a
`DesiredRelease` watch proposes a new image only once its artifact is
registered in the RollOps catalog (immutable digest, `app` role, same OCI
repository) and a release for it exists in the project. A newer tag on its own
reports `awaiting-release` (rollops `docs/image-automation.md`, "v1
DesiredRelease watches", on `main`). Observed on 2026-12-06 with vorhut
v2.2.69: kiln built and signed the image, and nothing moved until someone
registered the artifact and created the release by hand, with admin
credentials. So after every kiln build, a person with admin rights has to
step in. That contradicts the README's diagram, which shows the registry
feeding `rollopsd` directly. Kiln has no RollOps client today.

The candidate fix: right after signing, kiln registers the signed artifact
(digest, provenance) and creates the release in RollOps, using a scoped
credential that can only register, never plan, apply or promote. The README's
line "Kiln never applies" still holds, since registering is not deploying, but
the boundary moves, so this is an owner decision. Not implemented. Until it
is, no measured setup time for this priority is honest without counting the
manual step.
- Exit: a kiln build reaches a RollOps proposal (`releaseId` advanced in Git)
  with **0** manual registration steps and no admin credential on the box.
- Exit: on a clean machine the script takes a warden-gated commit through a
  kiln build to a RollOps deploy pinned by digest, in **≤ 30 min** of measured
  setup, **3** consecutive clean runs.
- Exit: a third party verifies the deployed digest back to the commit's
  warden note using only published public keys (transcript committed).
- Exit: a deliberately ungated commit is refused at deploy, and the refusal
  names the missing link.
- Status 2026-12-07: handoff designed in [ADR 0002](adr/0002-kiln-rollops-handoff.md)
  (accepted 2026-12-07: RollOps registers what it verifies; no RollOps
  credential on the box). [`evidence/2026-12-07-chain.md`](evidence/2026-12-07-chain.md): a
  local chain to a RollOps release in 17–18 s, three clean runs, with a
  third-party transcript and an ungated commit refused by name. No deploy (no
  cluster), and RollOps cannot yet verify a private-log signature.

**5. External validation.** Three developers outside klarlabs, each given the
priority 2 or 3 path and no help.
- Exit: **≥ 2 of 3** finish unassisted within the priority 2/3 time targets;
  every blocker is filed and triaged; each says whether they would keep it
  running (recorded verbatim).
- Feature work beyond reliability and verification waits for this exit.
- Status 2026-12-07: the kit is ready in [`trial/`](trial/README.md): owner
  guide, participant guide, three tasks, a record sheet and a blocker issue
  template. Not started; it needs a release carrying #104 and #105 first.

**Priority 1 itself** closes when, over **30 days**, the boxes need **0**
hand-posted statuses, every stalled state carries a definite check with a
reason, and a dead box is detected within one interval (rows 2–4 above).

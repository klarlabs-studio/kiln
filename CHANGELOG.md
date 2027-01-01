# Changelog

All notable changes to kiln are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and kiln adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **`kiln version` and `kiln doctor` report newer stable releases (#416).**
  On a terminal, kiln checks its public GitHub release once a day and prints
  a notice on stderr. Set `KILN_UPDATE_CHECK=0` to turn it off.

## [0.17.1] - 2026-12-28

A fix release: a re-attested note on a merge can now be verified, so
`KILN_REATTESTED` does what 0.17.0 described, and `kiln doctor` names the
QoS a box's gates really run at.

### Behaviour changes

Read these before upgrading a box.

1. **Under `KILN_REATTESTED=accept`, a verified re-attested note now
   stands in for a merge's gate (#422).** In 0.17.0 none ever verified,
   so the full gate always ran. Under `compare` the gate still runs, and
   the record can now say a note would have stood in.
2. **`kiln doctor` warns about a box whose unit asks for `Standard`
   (#349)**, the level `kiln box install` writes: its gates run at
   utility QoS. Nothing else changes.

### Fixed

- **`kiln doctor` names the QoS a box's gates really get (#349).** Since
  #212 the docs said that `ProcessType` `Standard`, which `kiln box install`
  writes, gives a gate the default QoS. It doesn't: launchd holds everything
  the gate starts at utility, and a child can't leave it; only `Interactive`
  gives default. doctor now warns about a box at `Standard` and names that
  level, and names `Adaptive`, like `Background`, as a background role. The
  units kiln writes are unchanged.

- **A re-attested note verifies against the watched branch (#422).** With
  `KILN_REATTESTED` at `compare` or `accept`, kiln verified a re-attested
  note in a repository that starts empty, without the source note warden
  reads to verify it (`source_note`). warden refused every re-attestation,
  a sound one included: `compare` recorded that the note would not have
  stood in, and under `accept` the full gate always ran. kiln now copies
  that source note in from the box's clone, its bytes hashed against its
  id. For a squash merge, warden also reads the commit the note
  re-attests from, which neither the merge nor the branch reaches: kiln
  now fetches it from the box's clone, checked like the commit, as the
  box holds the pull request's head it built. A note whose source note or
  source commit the box doesn't hold, or that names its source note other
  than as one full object id, still doesn't stand. When warden refuses a
  note, its own words now reach the box's log: `warden verify` no longer
  runs with `--quiet`.

## [0.17.0] - 2026-12-28

A release that keeps a busy machine for new work: a red pull request can
wait for an idle machine before it is rerun, and a rerun only because
kiln's tools changed comes last on every box, one at a time. A box can
build from a statement warden delivered, with no gate of its own, and
can record what a re-attested note on a merge would have done. A task can
name the paths it is about. `kiln box install` now carries every box
setting.

### Breaking and behaviour changes

Read these before upgrading a box.

1. **A rerun only because kiln's tools changed comes last, with no
   setting (#414).** After a kiln or tool update, red commits turn green
   later and one box at a time, not all at once.
2. **A build may wait up to one more minute for its slot (#414)** when
   another build took one less than a minute before.
3. **`kiln run` stopped before its build starts exits 75 in every
   phase (#399).** It exited 3 or 0 when stopped while it read its
   configuration or resolved the commit.
4. **A plan that uses `paths:` or `prove: {from: statement}` is refused
   by kiln 0.16.0 and earlier.**

Nothing else changes until you set it: `KILN_RERUN_RED`,
`KILN_REATTESTED` (default `off`), `KILN_STATEMENT_REQUIRE` and
`KILN_STATEMENT_WAIT` are off or empty by default. The same-tree count
(`KILN_SAME_TREE`) is on and only records; nothing is skipped.

### Upgrade notes

- **Check the units of boxes installed before 0.17.0.** A box installed
  from a shell that set `KILN_ADMIT_LOAD`, `KILN_ADMIT_WAIT`,
  `KILN_OVERSUBSCRIBED_LOAD` or `KILN_BUILDKIT_IMAGE` did not get them,
  unless they were written into its unit by hand. Run `kiln box install`
  again for the box from a shell that has them. The install prints every
  name it carries, and for a reinstall it says which unit values a shell
  value replaces and which it keeps.
- **To try the new settings,** set them in that shell and reinstall the
  box: `KILN_RERUN_RED=idle` holds the rerun of a red pull request for an
  idle machine; `KILN_REATTESTED=compare` records what a re-attested note
  would have done, and changes nothing else. Leave `accept` off until you
  have compared on your own merges.
- **CI's nox gate runs nox 1.75.2.** A fork with its own nox pin raises it
  the same way.

### The way back

Install 0.16.0 again (the Homebrew tap keeps one version: keep the 0.16.0
binaries before upgrading) and reinstall each box from its unit. 0.16.0
reads a ledger 0.17.0 wrote: it ignores the new fields of a run record
(`same_tree`, `reattested`, the statement fields) and drops them when it
next writes the ledger. It doesn't read `.kiln/waiting-reruns.json` or
the `tools-rerun` turn, and it doesn't read the new settings in a unit.
Take `paths:` and `prove: {from: statement}` out of a plan first: 0.16.0
refuses them.

### Added

- **A red pull request can wait for an idle machine before it is rerun
  (#412).** With `KILN_RERUN_RED=idle`, a box holds the rerun of a failed
  pull request head that failed on its own merits, with no new commit,
  until no other build waits for the machine. A head red for the box's
  reasons is not held: its rerun is its way back to green. A new head,
  `kiln retry`, or a head whose own trusted note stands in for its gate
  (which needs no slot) runs at once. A held rerun is logged every tick and
  listed by `kiln status`; the list is read as a plain file (no link
  followed, no waiting on a pipe, 64 KiB at most). Unset, such a head
  reruns at once, unless it reruns only because kiln's tools changed: that
  rerun comes last with or without the setting (below).

- **A re-attested note can stand in for a merge's gate
  (`KILN_REATTESTED`).** warden can carry a pull request's gate over to its
  merge commit as a re-attested note. A box decides what it does with one:
  - `off`, the default, changes nothing: the note never stands in, and the
    log says why.
  - `compare` runs the full gate of a trusted push to the watched branch
    as always, then judges the remote's note, as it stood before the
    gate, with the watched branch in place, and records whether it would
    have stood in, and why.
  - `accept` lets that note, judged the same way before the gate, stand
    in for the gate. Any doubt runs the full gate.
  - Never while the branch is red: the merge's first parent must carry
    the box's own green prove check on GitHub, read in one bounded call.
  - `kiln status` and `kiln run` show it, and `kiln box install` carries
    the setting.

- **A box can build from a delivered statement, with no gate of its own
  (ADR 0022, step 2).** With `prove: {from: statement, require: [...]}`,
  kiln reads the commit's v2 statement and checks it itself, with no warden
  program. The checks are the pinned keys, the commit and its tree, a full
  gate, every required step executed, and the same note on the remote.
  - **The box's floor.** `KILN_STATEMENT_REQUIRE` names the steps every
    statement must show on that box, on top of the plan's own list. Empty,
    the box builds nothing from statements.
  - **A commit whose statement hasn't arrived waits,** up to
    `KILN_STATEMENT_WAIT` (default 24h) from the first attempt; a retry
    after that fails at once. While it waits, or when the box could not
    judge the statement, no check is posted: a required check that is
    missing passes nothing, and the reason stands in the log and in
    `kiln status`. A verdict concludes a check of its own. A statement
    that doesn't count fails the commit at once.
  - **The box's repository.** A statement must name the repository the
    box's own remote names (`KILN_REMOTE_URL` or `GITHUB_REPOSITORY`),
    compared by host and path: the host without case, the path exactly
    but for a trailing `.git` or slash; scheme, user and the ports 22 and
    443 don't count; in git's `host:path` form only the login `git` is
    taken apart. A statement naming none is refused; a form kiln can't take
    apart, an `ssh://` URL included, is not judged.
  - **A new note is judged at the next tick.** The statement is the
    remote's note, never the box's copy. While a commit waits or is red
    for its statement, a tick reads only that note, and judges it again
    only when it is another object.
  - **Never for a fork's pull request.**
  - **Retired keys and fingerprints.** A retired key pinned by fingerprint
    (`KILN_RETIRED_KEYS`) counts up to its last signed commit. Commits,
    their trees and that history are read from the commits' own bytes,
    checked against their ids.
  - **A plan from the commit.** A release, or a trusted push to the
    watched branch, is judged again only when the plan that governs it
    changed, not the box checkout's.
  - **`kiln doctor`** checks such a box. warden is needed there only for
    the source summary a publish attaches.

- **A pull request whose own trusted note stands in for its gate no longer
  waits for a build slot (#398).** The box, and `kiln run`, check the note
  as the run would before asking for a slot: when it verifies, the box
  still holds it and the remote holds it too, and only `prove` is routed
  for pull requests, the run completes as a skip without one, also while
  every slot is held. Anything else, a note that changed during the checks
  included, leaves no record and no check and waits for a slot as before;
  the gate never runs without one. Pushes and tags still take a slot.

- **A reader for warden's signed statement, format 2 (ADR 0022, step 1).**
  kiln can now check a source proof delivered as a DSSE envelope with an
  in-toto statement (predicate `https://warden.klarlabs.de/provenance/v2`)
  by itself, with no warden program: the pinned public key itself, never
  the keyid, or a pinned fingerprint of the key the statement names, whose
  signature must then hold; retired keys by git's history; the producer's
  schema; commit, tree, kind, scope, required steps, policy, repository,
  reference and the clock. It gives all 75 of the producer's shared test
  vectors, pinned at warden v0.56.0, the producer's verdict and reason. It
  accepts no re-attested statement (one carried over to a squash merge),
  but checks the original inside it first: a source commit the clone lacks
  is refused with the command that fetches it, and an original no pinned
  key signed is refused for its signer. Nothing uses it yet: builds still
  take their proof as before.

- **A task can name the paths it is about (#400).** `paths: ["db/**", ...]`
  runs it on a push or pull request only when a matching file changed since
  the last commit on that ref where the task, as defined now and with the
  same plan, services, kiln and tools, passed. A moved submodule counts. A
  failed or skipped run never moves that base, so a failure can't turn green
  by a later unrelated change. It fails closed: no earlier pass, a rewritten
  branch, a shallow clone or a missing commit runs the task. Tags run every
  task. The run and the task's check say why it ran or was skipped.

- **Same-tree merges are counted dry (ADR 0021, step 1).** A trusted push
  to the watched branch that runs its gate now records whether its
  same-tree parent's proof would have stood in for it, or which condition
  stopped it, in the run (`same_tree`), the log and
  `kiln status --stats`. Nothing is skipped: the gate runs either way.
  `KILN_SAME_TREE=off` turns the count off. `kiln box install` carries the
  setting into the unit.

### Changed

- **The pre-push gate runs the tests once (#386).** The `test` step now
  takes the coverage floors from its own `-race` run (`coverfloor
  -all-tests`), so the separate `coverfloor` step, which ran the tests that
  reach a changed floor a second time, is gone. Which tests run, the hang
  guard, and that a failing test fails the gate are unchanged. When a push
  touches a floored package, every test runs afresh (`-count=1`).

- **CI installs warden v0.56.0** for the clean-machine verify and the
  real-warden tests (was v0.52.0), verified against its signed checksums as
  before. warden 0.57 writes the note format 0.56 reads first; older releases
  refuse it. The release from before merge-result proofs (v0.48.2) stays: it
  is the warden the too-old test needs.

- **The pre-push gate runs CI's nox gate.** `scripts/nox-gate.sh` runs the
  nox release and sha256 that `ci.yml` now passes to the shared workflow
  explicitly (no second pin), checks the archive on every run, and runs
  `nox scan` and `nox ci-gate` over the committed tree, as CI's "Security
  (nox)" job does. Off linux/amd64 it runs the same binary in docker.
- **CI's shared workflow is pinned at `24a4ab19`,** and CI's nox gate
  runs nox 1.75.2 (was 1.72.0). It no longer installs the retired taint-analysis plugin, whose rules nox has
  had built in since 1.33.0. The inline waiver for that plugin's one finding
  goes with it: nox counts a waiver that matches nothing as a scan that did
  not complete, and its gate fails.
- `.warden.yaml` no longer has the `hooks:` key, which warden 0.54 ignores
  and a later warden refuses.
- **The pre-push gate's lint, test and coverage measurement wait up to 60
  minutes** (were 15, 30 and 30). The limits are wall clock and guard
  against a hang; on a loaded machine lint ran out of 15 minutes while it
  still loaded the packages.

### Fixed

- **`kiln box install` carries every box setting.** `KILN_ADMIT_LOAD`,
  `KILN_ADMIT_WAIT`, `KILN_OVERSUBSCRIBED_LOAD` and `KILN_BUILDKIT_IMAGE`,
  set in the installing shell, were not copied into the unit, so a newly
  installed box ran without them. This release's new settings
  (`KILN_RERUN_RED`, `KILN_REATTESTED`, `KILN_STATEMENT_REQUIRE`,
  `KILN_STATEMENT_WAIT`) are copied too. A setting kiln reads is now either
  copied or left out on purpose (secrets, the rehearsal flag, values install
  writes itself), and a test keeps it so.

- **A rerun only because kiln's tools changed comes last, one at a time
  across the boxes (#414).** A tools update made every box rerun its red
  commits at once. Now such a rerun waits for an idle machine, on any
  branch and with no setting, and takes a turn shared by the boxes before
  it builds.

- **Two builds that start seconds apart no longer both pass on the same
  load reading (#414).** A build that gets its slot less than a minute
  after another took one gives it back and looks again once that start
  shows in the load: for one minute in all at most.

- **A `kiln run` stopped before its build starts exits 75 and says that
  nothing was built, whatever the phase** (#399). 0.16.0 covered only a
  stop during the wait for a build slot. A stop that came earlier, while
  the run read its configuration or resolved the commit, exited 3 with a
  wrong "not a git repository", or 0. A stop during the build exits 75
  too: the run did not finish.
- **The README installs kiln and warden by their full cask names**
  (`klarlabs-studio/tap/kiln`, #404). On a Mac that hadn't trusted the tap,
  Homebrew refused `brew tap … && brew install --cask kiln`; a cask named
  in full is trusted by the install itself. The weekly README check found
  it on its first run.

## [0.16.0] - 2026-12-26

A release that finishes what a stopped release left, builds each release
with its own commit's plan, and stops kiln from waiting where it doesn't
have to: a tag run keeps its place behind a busy machine, a box that
doesn't build tags names the tags that wait, and doctor reads the
settings the box really runs with. Every run with secrets now builds with
caches of its own. `kiln verify` accepts an image GitHub Actions attested
and never signed, when its policy says so.

### Breaking and behaviour changes

Read these before upgrading a box.

1. **A tag built by kiln 0.15 or earlier is refused on a retry.** Its
   provenance names no plan entry, so a retry can't prove that a published
   image is the one this plan builds. Name each image to replace with
   `kiln run --replace-unproven <image>@sha256:<digest>`; the run records
   it (#374).
2. **A tag whose commit never reached the watched branch is refused**,
   before anything is built. Merge it and tag the merge (#374).
3. **A tag run is built with its own commit's plan**, not the box
   checkout's (#374, ADR 0009 amended).
4. **`kiln run` stopped with Ctrl-C while it waits for a build slot exits
   75**, "not now", and says nothing was built. It exited 0 before (#399).
5. **A policy with `signature.provenanceOnly` is refused by kiln 0.15 and
   earlier.** The README's example now fetches its policy from the latest
   release, so it always matches the kiln a reader installs (#388).

### Upgrade notes

- **A box that signs with `KILN_COSIGN_KEY`** needs `KILN_COSIGN_PUBLIC_KEY`
  (the public half's path) to complete a retried release; `kiln box install`
  carries it into the unit. Without it, a retry that finds its images
  published is refused. `kiln doctor` warns.
- **Private registries and publish tokens** must come from the box's
  environment. A gate or task that read them from `go env -w`, `~/.npmrc` or
  Cargo's `credentials.toml` no longer sees them, because every run with
  secrets builds with fresh caches (#339).
- **`--replace-unproven`** takes `image@sha256:<digest>`, one per image.

### Disk and time

- A release needs about **1.1 GB free** while it runs, given back when it
  ends (measured for kiln itself; see *A run with secrets builds with its
  own caches* in operating.md).
- **Every push's gate on macOS compiles from cold**: about 2.5 minutes more
  for kiln itself, and 0.9 GB while it runs. Several boxes on one machine
  add theirs together while their runs overlap.

### The way back

Install 0.15.1 again (the Homebrew tap keeps one version: keep the 0.15.1
binaries before upgrading) and reinstall each box from its unit. 0.15.1
reads a ledger 0.16.0 wrote: it ignores the new `pipeline` and
`replace_unproven` fields of a run record, and drops them when it next
writes the ledger. An image 0.16.0 published carries `planEntry` in its
provenance; 0.15.1 doesn't read it, and a retry under 0.15.1 behaves as
before.

### Changed

- **A tag run waits for the machine instead of giving up after 15 minutes
  (#399).** `kiln run --event tag` keeps its place in the line for up to
  2 hours while every build slot is held or the load is high. It says
  every 5 minutes that it still waits, who holds the slot, and how long it
  has waited. At the ceiling it exits 75 as before and names it. Other
  events, and a run an agent asks for over MCP, keep the 15-minute wait.
  Nothing is built, recorded or signed before admission.

  **Changed exit code:** a `kiln run` stopped with Ctrl-C while it waits
  for a slot now exits 75 and says nothing was built; before, it exited 0.

- **A release is built with its own commit's plan (#374, ADR 0009 amended,
  decided by the owner).** A tag run uses the tagged commit's `.kiln.yaml`,
  and only when that commit is on the watched branch's first-parent history
  as the remote reports it at the start. Otherwise there is no release,
  refused before anything is built: a commit off the branch or on a merged
  side branch, a branch rewritten since the tag, a remote that cannot be
  asked, or a commit with no plan or a broken one. The box checkout's plan
  is no longer used or compared for tags. Before, a tag was built with the
  checkout's plan and refused when the two differed.

  **Upgrade note:** a tag whose commit never reached the watched branch is
  now refused; merge it and tag the merge. A box pinned to its checkout
  (`KILN_PIPELINE_FROM=operator`, or `--pipeline`) still builds tags with
  the operator's plan. Such a release now says so: a warning in the run log,
  and `pipeline.operator: true` in the run's record, with the folder and
  commit the plan was read from. An unpulled folder builds an old plan.

- **A retried tag no longer rebuilds images an earlier run published**
  (#374). It completes the release, as above. On a box that can't prove what
  it published, a found version tag now refuses the retry where it used to
  rebuild every image and move its tags. That is a box that signs with
  `KILN_COSIGN_KEY` without the new `KILN_COSIGN_PUBLIC_KEY` (the path of
  the signing key's public half; `kiln box install` carries it into the
  unit), or that signs keyless, which is not supported for this. Set
  `KILN_COSIGN_PUBLIC_KEY`, or name each image with
  `kiln run --replace-unproven <image>@<digest>`. A release that stopped
  halfway under kiln 0.15 or earlier can't be completed: each image it
  published is rebuilt that way, once its origin is known. A box with a repository signing key proves
  with its committed `cosign.pub` and needs nothing new. `kiln doctor`
  warns about a box that publishes images on tags and can't prove them.

### Added

- **A box that doesn't build tags says which tags wait (#373).** With
  `watch.tags: false` and a plan that does something on a tag, each tick
  lists the remote's tags (without fetching them) and names every one the
  box would otherwise build: in the box log, and at the top of
  `kiln status`, with the `kiln run --event tag` command that builds it.
  A tag already built, or overtaken by a newer release, is not named.

- **`kiln doctor` names what re-proving costs (#373).** Without
  `KILN_TRUSTED_KEYS` every run re-proves; the warning now adds how many
  runs did so on this box in the last 7 days, and their gate time, from
  the ledger.

- **`signature.provenanceOnly` in a verification policy (#388).** An image
  GitHub Actions attests with `actions/attest-build-provenance` carries a
  signed provenance attestation and no image signature, so `kiln verify`
  failed on it, the README's first example included. With
  `provenanceOnly: true` the signature link is reported as not required by
  the policy. The attestation must still be signed by the policy's identity
  and issuer (or key), and made by one of `provenance.builders`, which the
  line requires. Without it a missing signature fails, as before. The
  README's example uses it and shows its real output. A weekly workflow runs
  that example as written and opens an issue when it stops matching. That
  workflow never fails a check on main.

  **Upgrade note:** a kiln older than this release refuses a policy with
  `provenanceOnly` as an unknown field.

- **A tag's release that stopped halfway is completed, not rebuilt** (#374).
  Before a tag's run builds anything, it reads what an earlier run of the
  tag published. An image whose tags name one digest, signed and attested
  with the box's key for this repository, tag, commit and the tag's plan
  entry for that image, is left as it is and recorded as reused. An image
  found without that proof refuses the run, named, before anything is
  built. That includes every image built by kiln 0.15 or earlier: its
  provenance names no plan entry. Provenance now records `planEntry`, a
  digest of the image's entry in the plan. `kiln run --replace-unproven
  <image>@<digest>`, with the digest the refusal named, rebuilds it and
  moves its tags. It is typed for one run, never set by a box, and the run
  record keeps it as typed and names the digest each image replaced. A registry that can't be read refuses the run, and a reused tag
  moved during the run fails it. `latest` is never moved back. With a public
  key set, each new image is verified with it once after signing, so a key
  pair that doesn't match fails the first release. See "A release that
  stopped halfway" in docs/operating.md.

- **Every run's record names the plan that governed it**: its `pipeline`
  entry has `from` and `why`, as the run log already did.

### Fixed

- **`kiln doctor` checks the settings the box runs with (#383).** Every
  check that reads a setting a box's unit carries now reads the installed
  unit of the checkout, and only without one this shell. Before, the
  remote URL, the signing settings, retired keys, the GitHub App,
  `KILN_CONFINE`, the age identity and cosign variables, the Go cache and
  warden's summary signer came from the shell running doctor. So doctor
  warned "no URL pinned" for a box whose unit pins one, and could mix the
  unit's trusted keys with the shell's retired ones. The remote line says
  where the URL came from; programs are looked up on the unit's `PATH`.

### Security

- **Every run with secrets builds with caches of its own (#339).** Before,
  only a publish's builds did (#340). Now a push's and a tag's gate (setup,
  warden, nox), their tasks, and a scheduled task with a write token each
  get an empty Go module cache, Cargo home, npm cache and, on macOS, Go
  build cache. The set is made before the phase's first command and removed
  when the phase ends, also when it fails or is cancelled. The event
  decides, before anything runs; no pipeline file turns it off. On macOS a
  run without secrets is not confined and could write the box's caches,
  which Go and Cargo compile from without checking them against the
  lockfile again.
- **On macOS a run without secrets gets a scratch `HOME`** with its tool
  caches, as a confined run on Linux does. It is hygiene, not a boundary:
  such runs share the box's uid, so they can still poison each other, and
  ADR 0020's second user closes that.
- **A scratch `HOME` no longer comes back after the run.** Go's telemetry is
  off in it, on Linux too. Before, the first `go` command in it started a
  child of its own session that wrote there after `go` exited, so a
  `kiln-confine-*` folder was left behind for every run without secrets
  that ran `go`.

  **Upgrade note:** every push's gate on macOS now downloads its
  dependencies and compiles from cold; see *A run with secrets builds with
  its own caches* in operating.md for the cost. A gate or task that read a
  private registry or a publish token from `go env -w`, `~/.npmrc` or
  Cargo's `credentials.toml` must get it from the box's environment
  instead, as releases already had to.

## [0.15.1] - 2026-12-25

A fix release for what the first day on 0.15.0 showed on 16 boxes. A pull
request whose commit was gated before it was pushed is no longer gated a
second time. A box reinstall keeps the settings of the unit it replaces. Go
build caches are capped in total, so a machine with many boxes no longer
fills its disk. kiln is now licensed under Apache-2.0.

### Upgrade notes

1. **Go caches:** existing boxes get the total cap (16 GiB) and the free-space
   floor (10 GiB) without setting anything. For the old behaviour, a cap per
   cache only, set `KILN_GOCACHE_TOTAL_MAX_SIZE=0` and
   `KILN_GOCACHE_MIN_FREE=0` and reinstall the box.
2. **Reinstalling a box is safe from a plain terminal:** the settings come from
   the installed unit. Read the printed notes. A unit kiln can't read whole,
   one with an `EnvironmentFile`, or one whose engine record and
   `DOCKER_HOST` disagree is refused, by name.
3. **Licence:** releases from 0.15.1 on are Apache-2.0; releases published
   under MIT keep that licence.

### Added

- **A trusted start also sweeps without a record, observing first.** A run
  can delete its own sweep record, and what it left behind then outlived
  every record-based sweep. Where no other run of the box user can be alive,
  inside a shared user's run lock or on a box no other box unit shares its
  user with, every trusted start now looks for every process of the box user
  that hangs off launchd. It spares kiln's own ancestry and work, the pinned
  engine's process tree and the system's own agents. By default it only logs
  one line per process it would end (pid, name, start, why) and ends none:
  which processes make up a moved box's engine can't be checked before a box
  has moved. It logs what it spares, too. `KILN_SWEEP_UNRECORDED=end` in the
  box's unit ends them on a box without a docker engine (with one pinned it
  keeps trusted runs out: a run can serve its own listener on the engine's
  socket), checks for scheduled jobs again after ending anything, and keeps
  the trusted run out whenever it can't read something. `kiln doctor` says
  which mode each box is in. Record deletion stays open in
  the threat model: observed, not yet ended.

- **`kiln doctor` names a box checkout that lags its watched branch (#378).**
  kiln never moves a box checkout, and its `.kiln.yaml` still governs pull
  requests, scheduled tasks, tags and the watch settings, while a push to the
  watched branch follows its own commit's plan (ADR 0009). Until now only the
  box log said a checkout lagged. Doctor now asks the pinned remote once and
  says whether the checkout is level with the branch, behind it, ahead of it
  or diverged, and whether its plan differs from the branch tip's (naming each
  difference, as a refused tag does). For a checkout that is only behind, it
  gives the fast-forward: a fetch from the pinned URL (without credentials)
  and a `merge --ff-only` of the exact commit it looked at, every value quoted
  for the shell. It names a `.kiln.yaml` with uncommitted changes, and reports
  a remote it can't ask as unknown, never as level. It moves nothing.

### Changed

- **Go build caches are capped in total, and trimmed further when the disk
  runs low (#367).** `KILN_GOCACHE_MAX_SIZE` (10 GiB) applies to each cache
  separately, and every box has two, so 16 boxes held 33 GB while the disk
  had 4 to 6 GB left. Now one tick at a time also trims every cache kiln
  claimed under the base together: down to `KILN_GOCACHE_TOTAL_MAX_SIZE`
  (default 16 GiB), oldest first across boxes, then further while the
  volume has less free than `KILN_GOCACHE_MIN_FREE` (default 10 GiB),
  stopping as soon as that is met. Nothing touched in the last hour is
  removed, and the tick log warns when only such entries were left. The
  lock in the base is never waited for, and the pass runs at most every ten
  minutes. `kiln doctor` shows the total and the free space.

  **Upgrade note:** existing boxes get the total cap and the floor without
  setting anything. For the old behaviour, a cap per cache only, set
  `KILN_GOCACHE_TOTAL_MAX_SIZE=0` and `KILN_GOCACHE_MIN_FREE=0` and
  reinstall the box (`kiln box install` carries both). A box with its own
  `KILN_GOCACHE` is not part of another base's total.

- **The licence is now Apache-2.0 instead of MIT.** You may still use, change and
  sell it freely; new are an explicit patent grant and that changed files must
  say so. Releases published under MIT keep that licence.

### Fixed

- **A commit with a pushed, trusted note is no longer gated again on a box
  that hasn't fetched the note yet (#384).** A skip rests on one exact note,
  held by the box before and after warden verifies it and held by the
  remote (#199). kiln read the box's note before warden verify had fetched
  the remote's, so a pull request gated elsewhere and pushed with its note
  ran the whole gate again on its first tick (since 0.15.0; 0.14.2 skipped
  it). kiln now brings the remote's note for the commit in first, from the
  pinned URL with its own token. The box's notes ref takes the remote's
  history, as warden's own fetch does, so later fetches still fast-forward;
  only notes that have really diverged get the note added on top. A note the
  box already holds is never overwritten, and a symbolic notes ref is
  refused. A fetch that fails stays a re-prove, and says why.

- **`kiln box install` starts a reinstall from the unit it replaces
  (#381).** It used to build the unit from the installing shell alone, so a
  reinstall from a terminal that didn't set them dropped `KILN_COSIGN_KEY`,
  `KILN_TRUSTED_KEYS`, the GitHub App settings and `KILN_MAX_PARALLEL`. It
  also reset the interval to 5 minutes and replaced a wrapper program. Now
  the unit's settings are kept: its variables (one install doesn't know
  included), `PATH`, the interval, the branches-only mode, a program other
  than kiln, and its `KILN_KUBECONFIG`. The installing shell or a flag
  replaces a value only when it sets one. Every value kept over the shell's,
  replaced or not carried over is printed by name. A hand-added `KUBECONFIG`
  without the opt-in is not turned into one: install names it and says how
  to keep it with `--kubeconfig FILE`. The unit's docker engine stays unless
  the installing shell sets `DOCKER_HOST`; if that changes it, both engines
  are named. A kept `KILN_KUBECONFIG` passes the same check as
  `--kubeconfig`. A `KILN_REMOTE_URL` or `KILN_REMOTE_URLS` entry with a
  credential refuses the install, and the remote is always printed
  redacted. A unit from before the engine record keeps the engine its
  `DOCKER_HOST` names; a record and a `DOCKER_HOST` that differ refuse the
  install, naming both. A secret (a non-empty
  `COSIGN_PASSWORD`, a value holding an age identity) is never copied, only
  named. An interval under a minute is raised to the floor. A wrapper's
  extra arguments are counted and pointed at, never printed. A Linux unit
  that reads an `EnvironmentFile`, has an `Environment=` line it can't read
  whole, or that install can't read at all refuses the install rather than
  losing what is in it.

## [0.15.0] - 2026-12-25

This release lets a box run as its own user, alone or in a group of boxes
that share one (ADR 0015, ADR 0017 and its amendment 1). It also hardens
every trusted decision against a clone an untrusted run could write.
Publishing builds start from nothing of earlier builds, and a release no
longer stops halfway. Several changes alter what a box does without being
asked, and two stop a box until its operator acts, so read the upgrade notes
and the box checklist before rolling it out.

### Upgrade notes (behaviour changes for box operators)

kiln is pre-1.0, so these come in a minor release.

- **Every box needs one `kiln box install` after the upgrade.** Two settings
  now come only from the box's unit, and every unit installed before this
  release lacks them:
  - **The repository** (`KILN_REMOTE_URL`, #220, #236). Without it, a box
    names no repository: its checks are off, every pull request is treated
    as a fork, push and tag claims are refused, and a branch build publishes
    only its `sha-` tag.
  - **The docker engine** (`KILN_DOCKER_ENGINE`, #262, #270). Without it,
    trusted runs wait.

  `kiln box install --dir <checkout>` writes both, but it does not keep the
  other settings of the unit it replaces (#381). It takes the carried
  settings (`KILN_COSIGN_KEY`, `KILN_TRUSTED_KEYS`, the GitHub App settings,
  `KILN_MAX_PARALLEL`, …) and `PATH` from the shell it runs in. The interval
  comes from `--every`, which defaults to 5 minutes. The program is the kiln
  binary that runs the install, so a wrapper program the unit started is
  replaced. See step 4 of *Upgrading boxes*. `kiln doctor` names a box that
  lacks the repository or the engine.
- **A hand-added `KUBECONFIG` in a box's unit no longer reaches a cluster
  (ADR 0013).** Every process kiln starts now gets `KUBECONFIG` set: the one
  file the box opted into (`KILN_KUBECONFIG`, written by
  `kiln box install --kubeconfig FILE`), otherwise `/dev/null`. A unit that
  had `KUBECONFIG` added by hand has no opt-in, so a `k8s://` signer or a
  test cluster its runs used reaches nothing. Reinstall it with
  `--kubeconfig FILE`. A file under `~/.kube`, or a copy of
  `~/.kube/config`, is refused: that is where the operator's own clusters
  are, often production as the current context. Give the box a dedicated,
  least-privilege file outside `~/.kube` first, and make whatever renews its
  token write there too.
- **A push to the watched branch builds with its own commit's `.kiln.yaml`
  (ADR 0009, #219).** Until now every run followed the box checkout's file,
  and kiln never moves the checkout. Now a trusted push to the watched branch
  follows the plan its commit carries (the checkout's `watch:` block aside);
  pull requests, scheduled tasks, tags and the watch settings still follow the
  checkout's. A box whose checkout lags its branch would build pushes and pull
  requests under different plans: bring each checkout to its branch before
  the upgrade. The box log warns on every run while it lags.
  `KILN_PIPELINE_FROM=operator` keeps every run on the checkout's file.
- **A remote URL that carries a credential stops the box at boot (#288
  review).** A password, or any user name over https, in `KILN_REMOTE_URLS`,
  `KILN_REMOTE_URL` or the clone's remotes is refused. The box authenticates
  with its token or GitHub App.
- **Publishing builds start from nothing of earlier builds.**
  - Each image publish makes a BuildKit builder of its own (the
    `docker-container` driver, BuildKit pinned by digest) and removes it
    afterwards. The engine must be able to pull that image, and base images
    come from the registry, not the engine's local store.
  - `goreleaser`, `docker build` and `docker buildx build` get fresh Go,
    Cargo and npm caches, and don't read Go's user env file or npm's user
    `npmrc`. A release that took a private registry, proxy or token from
    those files needs it in the box's environment instead (`GOPRIVATE`,
    `GOPROXY`, `npm_config_registry`, …).
  - Expect cold builds.
- **A tag whose commit carries another `.kiln.yaml` is refused (#374).** A
  tag builds with the box checkout's plan. A tag whose commit's plan differs
  (`watch:` aside) is now refused before anything runs, naming each
  difference; bring the checkout to the tag's plan and run the tag again.
  Before the first artifact is published, every image's Dockerfile and
  context are looked up in the commit, and a plan that can't finish
  publishes nothing.
- **Git LFS paths are checked out as their pointers (#238).** A box whose
  builds need the objects sets `KILN_GIT_FILTERS=lfs`. Your global
  `core.autocrlf` and git attributes no longer change what a build sees, and
  a partial (blobless) clone can't be checked out.
- **A box that refuses to build fails `Kiln / Prove` (#351)** on each commit
  waiting on it, with the reason and what clears it, instead of leaving
  pull requests without a check.
- **A trusted run waits while a container on the box's engine can write
  what it reads (#262):** a writable mount of the clone, the git
  configuration, `PATH` or kiln's records, or a privileged, host-pid or
  socket-mounting container.
- **Signing keys encrypted to classic X25519 recipients still sign, with a
  warning (#272).** `kiln signing init` refuses a classic recipient;
  rotate the key as [docs/signing-key-rotation.md](docs/signing-key-rotation.md)
  describes.
- **A plain `kiln box install` refuses a box that runs as its own user.**
  Reinstall it with `--user`.

### Upgrading boxes

After `brew upgrade --cask kiln` (or replacing the binary) on a box machine:

1. **warden first.** Every gate feature this release reads needs warden
   v0.49.0 or later (timings, tree keys); status publishing needs v0.50.0,
   advisory steps v0.51.0, and retired keys on the commit key a warden with
   warden#510. kiln's own CI runs v0.52.0.
2. **Run `kiln doctor --dir <checkout>` in each box before anything else.**
   It names each box whose unit lacks the repository or the engine pin, a
   remote URL with a credential, and a classic signing key.
3. **Bring each box checkout to its watched branch** (`git -C <checkout>
   merge --ff-only origin/<branch>` after a fetch), so its plan is the one
   its pushes will now follow.
4. **Reinstall every box, in one sitting:** `kiln box install --dir
   <checkout>` as before (with `--user` for a box that already runs as its
   own user). A box left on its old unit waits, or builds no checks.
   A plain reinstall does not read the unit it replaces (#381). Before it:
   - Copy each unit (`~/Library/LaunchAgents/de.klarlabs.kiln.<box>.plist`,
     or the systemd user service and timer).
   - Run the install from a shell that sets every `KILN_` variable and the
     `PATH` that unit sets, and give `--every` the unit's interval.

   - A unit with a hand-added `KUBECONFIG` (a `k8s://` signer, a test
     cluster) needs `--kubeconfig FILE`: its runs get `/dev/null` otherwise
     (ADR 0013). The file must live outside `~/.kube`, and whatever renews
     its token must write there.

   After it, compare the new unit with the copy. A box that ran through a
   wrapper program, rather than kiln itself, needs that program put back in
   the new unit. `kiln box install --user` moves an installed box's settings
   as they are.
5. **Run `kiln doctor` again** per box: the engine pinned, the repository
   named, the notes push probe passing (#204). A box still running as the
   operator gets a warning, which is expected until it moves.
6. **Boxes whose publishes used per-user registry settings:** put them in
   the box's environment before the next release.
7. **Boxes with Git LFS content their builds need:** set
   `KILN_GIT_FILTERS=lfs`.
8. **Moving a box to its own user** is separate, and optional for this
   upgrade: `kiln box install --user auto` (or `--share-user` for a group)
   writes a root script to review and run. See operating.md, *A box user of
   its own*.

**The way back:** before a box has moved, put the 0.14.x binary back; the
reinstalled unit's new settings are ignored by it. A box that has moved goes
back through its move's rollback first. Proof notes, the ledger and signing
keys work both ways.

### What stays open

From the threat model ([`docs/threat-model.md`](docs/threat-model.md)):

- **A box running as the operator (B2-I3, #237, #262).** This release ships
  the means, not the result: until a box runs as its own user, what an
  untrusted run leaves behind, the operator's credentials and one uid shared
  by every box stay in reach, and the process sweep is off.
- **Within a group of boxes on a shared user** (ADR 0017 amendment 1): the
  boxes of a group can reach each other's clones, key and engine; between
  groups they can't.
- **Record deletion:** a run can delete its sweep record, and a process it
  left behind then outlives later sweeps; the guards' kept hashes still
  catch what it writes to watched files. A user per box would allow a sweep
  without a record, which kiln does not do yet.
- **The docker socket from a gate (B2-E2):** what a gate does through the
  socket while it runs is not covered; on Linux a container is outside the
  run's Landlock domain.
- **Runs without secrets on macOS (#339)** still use the box user's `HOME`
  and caches; publishing runs no longer read them.
- **Caches scoped by trust beyond Go (#195):** design.
- **The signing key's rotation (#272)** is the owner's step.
- **warden pushes notes with the operator's credentials (#204)** where
  `status.enabled` is set, until warden can use a box credential.
- **Key rotation or private Rekor for admission (B5-S3)** is on RollOps' side.
- **Accepted residuals:** a gate exhausting the box (B2-D1), who triggered a
  run (B3-R1), repository names visible between boxes (#288), and the shared
  build slots' order and timing between boxes (B2-D2).

### Added

- **Boxes can share a user on purpose (ADR 0017 amendment 1).** `kiln box
  install --user X --share-user` installs a box as a user other boxes run
  as too, and marks its unit `KILN_SHARED_USER=1`. Without the flag the
  install refuses, as before, and names it. With it, every other box of
  that user must carry the mark: one installed as its user's only box is
  reinstalled with the flag first. Another name of the same uid is refused
  whatever the flag. The root script checks the same. Doctor reports a
  group whose units all carry the mark, and names the boxes that lack it.
  Inside a group, each box's runs can still write the others' clones,
  ledgers and guard records, and the boxes share one warden key and one
  engine.
- **The boxes of a shared user work one at a time.** Every run of a box
  marked `KILN_SHARED_USER=1` takes the user's run lock first, before the
  repository lock and the fetch, and holds it until it ends: ticks, `kiln
  run`, agent runs, kilnd and republishes. The lock is a file root makes
  when a box joins the user, which the box user can lock but not delete or
  replace; kiln refuses to run without it, and doctor and `kiln box install
  --share-user` say so. A tick that finds the lock busy ends at once and
  keeps its turn. A free lock goes to whoever asks until a box has been
  sent away three times in a row; then it is that box's, the
  longest-waiting first. A turn lapses
  after three of its box's ticks, an hour at most. Sweeps of the user's
  processes happen only inside the lock, and a trusted run sweeps from every
  pending record of the user, not only its own box's, before anything is
  compared.
- **A plain `kiln box install` refuses a box that runs as its own user.** It
  wrote an agent beside the box's system unit, so the box ran twice, once
  with your HOME. Its unit is root's: `kiln box repin` changes its engine,
  `kiln box uninstall` prints how to remove it, and neither touches its
  `KILN_SHARED_USER` mark.
- **`source.retiredKeys` in a verification policy (#335).** A retired gate
  key is trusted up to the last commit it signed for (`lastSigned`): a
  summary it signed counts only for that commit or an ancestor, which `kiln
  verify` asks of a clone (`--dir`). Without one it refuses that summary and
  says to pass `--dir <clone>`. The policy needs the current key in
  `source.keys`, a retired key in the same form (base64 ed25519), a full
  commit id (SHA-1 or SHA-256), and no key in both lists, however either
  is written.
- **kiln counts passing gates whose `warden/gate` status isn't `success`
  (#343, warden ADR 0015 §1).** After a gate that ran and passed, where the
  commit's `.warden.yaml` sets `status.enabled: true`, kiln reads the commit's
  status from the forge and records `success`, `missing`, `pending` (a partial
  gate's, on purpose), `failure`, `error` or `unknown` (kiln couldn't read it;
  never counted as missing) on the run. It never changes the verdict.
  `kiln status` shows it, `--list` marks a status that isn't `success`, and
  `kiln status --stats` counts them. It reads the forge, not warden's output,
  so it works with any warden.

- **The gate's peak memory (#192).** Each run records the peak resident memory
  of the gate's largest process: warden or a process it waited for, from the
  kernel's accounting. `kiln status` shows it for a run, and
  `kiln status --stats` gives p50, p90 and max, with untrusted runs apart and
  runs without a figure counted. It isn't the tree's sum and leaves out
  containers, and the output says so.

- **`KILN_RETIRED_KEYS` on the commit key too (#330).** The commit key's
  provenance skip and the source summary (`warden attest`) now pass each
  retired key as `--retired-key`, when the box's warden takes it there
  (warden#510, the release after v0.49.0). kiln reads that from warden's help:
  for verify, the flag's description saying it applies to the commit key too;
  for attest, the flag itself. An older warden isn't given it, and the box says
  so once per use. `kiln doctor` says where the retired keys are used, and
  warns only when nothing takes them.

- **Per-step gate timing: `kiln status --stats --steps` (#192).** With warden
  v0.49.0 or later, each run records warden's own timing of the gate's steps
  and batches (`warden run --timings-json`); kiln asks only a warden whose
  argument check names the flag. `--steps` shows, per step, p50/p90, how often
  it executed, didn't (cached, predicted, skipped) or was never reached, and
  in how many of those runs the gate failed or was inconclusive (the gate's
  own verdict, not the run's), with the batches' share of the Warden phase.
  Untrusted runs appear apart. kiln reads the document as hostile input: a
  directory of the run's own, `O_NOFOLLOW|O_NONBLOCK`, a regular file of the
  gate's user only, 256 KiB, every duration within the Warden phase kiln timed,
  and step names recorded by place unless plain. Timings never change a run's
  result.

- **`KILN_RETIRED_KEYS`: proofs a retired gate key signed stay usable after a
  rotation (#323).** Each entry is `<fingerprint>@<full commit id of its
  last_signed>`, operator-pinned like `KILN_TRUSTED_KEYS`; a malformed one
  stops boot, naming the setting. The tree and equivalent proof keys pass each
  to `warden verify` as `--retired-key` (warden v0.49.0, warden#502), so a
  proof the retired key signed is lent only from its `last_signed` or an
  ancestor. An older warden isn't given the flag; the box logs that once and
  proves the work again, as before. The commit key's skip and the source
  summary wait for warden#503.

- **`kiln retry`: the operator asks a box to run a commit again now (#194,
  ADR 0018, accepted by the owner 2026-12-22).** `kiln retry --box NAME --sha <full id> --reason …`
  writes a request into a directory only the operator can write. The box acts
  on it at its next tick, once, for a ref of the commit whose latest run
  failed (the first in job order if several did; a second request takes the
  next), and skips only the wait: every check still applies, and the gate
  runs whatever proof exists. A ref that succeeded is not run again, so
  nothing is published twice. The run is recorded with the trigger `requested` and the
  request. A box on its own user reads `/Library/Kiln/retry`
  (`/var/lib/kiln/retry` on Linux), which its install makes the operator's; a
  box running as the operator reads `kiln/retry` in the operator's
  configuration. There is no MCP tool for it. On a box that still runs as the
  operator, a gate could write a request too, which only moves a retry of a
  failed commit earlier. The reason is kept as one line, without control
  characters.

- **The gate's time, split by phase (#192).** Each run now records, apart
  from `timing.gate`, how long the gate's phases took:
  - `timing.checkout`: making the disposable worktree at the commit;
  - `timing.materialize`: carrying the clone's dependencies in;
  - `timing.setup`: `prove.setup`;
  - `timing.warden`: warden itself, and nox after it;
  - `timing.cleanup`: removing the worktree.

  A phase that did not run is left out, so it does not read as instant. A
  slow checkout or cleanup is no longer read as a slow gate. The watch
  loop's fetch is not recorded per run: one fetch serves every run a tick
  finds.

- **The pre-push gate checks the coverage floors CI enforces (#316).** A
  push the gate passed could still fail CI on coverage (#313: `mcpsrv` at
  74.2% against its 75% floor), because only CI measured the floors. A new
  `coverfloor` step takes the floored packages a push changes from warden's
  change set, runs the tests of every package that imports one with
  `-coverpkg` set to those floors, and compares each with `.coverctl.yaml`,
  measuring as CI does. When those tests fail it shows their output. Two
  cases still fail only in CI: a change outside a floored package that
  lowers it, and a figure that differs on Linux because of build-tagged
  files. A push that touches no floored package exits at once, and an empty
  change set (a box gating main) measures nothing; a change to
  `.coverctl.yaml`, `go.mod` or `go.sum` checks every floor. It needs no new
  tool on PATH. It is commit-scoped for warden, so kiln's own proofs are no
  longer reusable by tree (`KILN_PROOF_KEY=tree`, which no box sets).

- **`kiln box ack-tools` keeps the record it replaces (#314).** Accepting a
  change used to lose the record's evidence: the run that took it, how it
  ended, and what it fingerprinted. Before it takes a fork's record again or
  removes a run's, `ack-tools` now keeps the record byte for byte in
  `acknowledged/` beside the records (mode 0600, the newest 20 per record),
  under the record's lock. If it cannot keep it, it replaces nothing and the
  refusal stands. `kiln box tools-report --acknowledged` (MCP
  `kiln_tools_report` with `acknowledged`) lists them. Evidence only:
  nothing that decides a refusal reads the archive, and what is trusted is
  unchanged.

- **Why each run ran, and the status post's time (#192).** Every run now
  records its trigger apart from its outcome: the first attempt, a retry
  after the commit's own failure, the box's or a publication's, a change of
  inputs, a head that came back, again after a success, by hand (`kiln run`,
  `kiln_run`), a republish, or a scheduled task. It also records which
  attempt it is. Posting the prove check's result is timed apart from the
  note's publication (`timing.status`). `kiln status --stats` counts
  attempts by trigger ("unrecorded" for older runs), and splits the results
  that stood on an existing proof into `reused_note`, `reused_tree` and
  `republished` (all verified). Older ledgers load as before. Read-only:
  nothing about admission, retries or the gate changes. **For scripts:**
  `by_outcome.reused` in `kiln status --stats --json` is now
  `by_outcome.reused_note`. Trigger and attempt are read from the ledger,
  which keeps the newest 500 runs: a commit whose earlier runs were trimmed
  reads as `first`, with a low attempt number.

- **`kiln box tools-report`: the tool guard's evidence, read only (#179).**
  A Homebrew upgrade during a gate left a refusal that mixed the operator's
  upgrade with whatever else had changed, and the record could not say which
  run it was or whether that run's end was ever observed. Each record now
  names its run and how it ended (succeeded, failed, cancelled, or
  inconclusive because the machine was oversubscribed or the build host
  failed). A comparison at the run's end that fails is recorded with why,
  instead of leaving the record as it was at the start. The new command (and
  MCP tool `kiln_tools_report`) reads every record without writing: which run
  took it, how far it was observed (to the end, end not compared, never
  observed, or a legacy record), each refused path, and whether the file each
  path ran when recorded is still as recorded, not, or gone. It names no
  actor, acknowledges nothing, and the refusal now points to it.
  docs/operating.md says how to keep the evidence and how to recover through
  a clean signing runner instead of acknowledging. Nothing that refused
  before passes now.

- **Boxes on their own users share the machine's build slots (ADR 0017,
  change 2).** The `kiln box install --user` script makes a `_kiln` group,
  adds the box user and you to it, and makes `/Library/Kiln/slots`
  (`/var/lib/kiln/slots` on Linux) root's, group `_kiln`, 2770, under
  ancestors only root can write; the box's unit names it as
  `KILN_SLOT_DIR` unless it names one already. A `_kiln` user stops the
  script. In a group-writable slot directory, slots, queue places and the
  queue's counter are made group read-write whatever the umask, so every box
  user can take them in turn.

- **Doctor checks boxes against ADR 0017 (change 3).** It names boxes that
  share a user (each one's runs can write the others' clones, ledgers and
  guard records), says a box running as a login account gets no sweep of
  what its untrusted runs leave behind (#237), and reports, per box user,
  whether its pinned docker engine is its own: an engine another account
  runs is a warning, since every container the box starts reaches what that
  account reaches.

- **`kiln box install --user auto` installs a box as its own user,
  `_kiln-<box>` (ADR 0017, change 1).** A user per box, so no box's runs
  share a uid with another's. Doctor's advice for a box running as you, as
  root or as a login account names that user rather than a shared `_kiln`,
  and a refused `--user` suggests it. `auto` is no longer a user name a box
  could be installed as by mistake.

- **Merge-result proofs, opt-in per box (#208, ADR 0016).** A pull request
  whose head was gated locally no longer pays a full gate on the box after
  `gh pr update-branch`. With `equivalent` in `KILN_PROOF_KEY`
  (`equivalent` or `tree,equivalent`), the trusted proof of the merge result
  the operator gated with `warden run pre-push --merge-result origin/main`
  stands in for the update-branch commit with the same tree and parents.
  warden decides it (`verify --proof-key equivalent`, pinned keys only) and
  kiln checks it again itself: the same tree and ordered parents read with
  replace refs off, and a base parent on the watched branch's first-parent line as the remote
  names it. The lent proof rests on one note object held by the box and the
  remote, as a tree reuse does. Every refusal (drifted dependencies, a
  commit-scoped step, another merge, an unpinned, tampered or unsigned note)
  and a warden too old to know the key runs the gate, and is logged. Only for
  a trusted head; a fork's run never borrows a proof. Needs a warden with
  merge-result proofs (warden#448, not yet released); setting it on a box is
  the owner's call.

- **`kiln status --stats`: how long a commit takes to a verified result
  (#192).** The Throughput baseline (#190, step 1). Over `--window`
  (default 24h) it reports results, verified results per hour, p50 and p90
  from the moment the box first found the commit eligible to its verified
  result, runner minutes per result, retries, the inconclusive rate and
  each outcome (passed, reused, failed, inconclusive, publish failed,
  environment). A commit whose last attempt was superseded (its head moved
  on) is counted apart, never as a result; its runs still count as runner
  time, attempts and retries. `--box all` gives every installed box and the
  machine, and `--json` the same as data. Attempts of one commit of one ref
  are one result. Each run now records `timing.discovered`, kept across
  deferrals in `.kiln/discovered.json`, and splits its queue time into
  `load_wait` and `slot_wait`. That file and `.kiln/baseline.json` are
  now written like the ledger, to a fresh temporary file renamed into
  place, so a link at either is replaced, never written through. Read-only: nothing about admission or the
  gate changes. Older ledgers load: a run without `discovered` is measured
  from its start less its queue time.

- **Boxes can run as their own user (#227, ADR 0015).** `kiln box install
  --user _kiln` writes the privileged steps to move a box off your account
  as a script for you to copy where only root can write, review and run with
  `sudo /bin/sh`; kiln itself
  never runs `sudo` and changes nothing, not even your clone. The box moves
  as installed (its command, interval and settings come from its unit). The
  script fixes `PATH`, names every command absolutely, never lets root
  change a path a user controls, preflights the GitHub App, Docker and the
  kiln binary, cuts over last while holding the box's lock, and puts
  everything back on a failure, your home's mode included. It refuses a
  unit program that is not a plain absolute path (on Linux `ExecStart=+…`
  would run as root) and any credential from `~/.kube`, `~/.aws`,
  `~/.ssh` and the other credential directories, or a copy of
  `~/.kube/config`. Set-aside units go to `kiln-migrated/`, never left
  where launchd or systemd loads them. A migrated box's unit names no output file:
  kiln opens its log itself with `O_NOFOLLOW` (`KILN_BOX_LOG`). The script creates a hidden system user, closes your home
  (`chmod 700`), checks as that user that none of `~/.kube`, `~/.aws`,
  `~/.config/gcloud`, `~/.azure`, `~/.ssh`, `~/.config/gh` or your keychains
  is reachable, and only then moves the box: the old LaunchAgent is set
  aside, not deleted, and the checkout is copied, not moved. Then a
  LaunchDaemon with `UserName` starts it (on Linux, a system unit with
  `User=` and `ProtectHome=yes`). Credential files referred to from your
  home are installed for the box user. `PATH` entries and a `DOCKER_HOST`
  in your home are dropped, with a note. `kiln doctor` warns about a box
  that runs as you, as root or as any login account, and about tool
  directories another account owns while boxes still run as you; run as the
  box user, it reports any other home's credentials it can reach,
  `/Users/Shared` included. `kiln box
  list` shows who each box runs as, and `kiln box uninstall` prints the root
  commands for a migrated box. A plain `kiln box install` now refuses a
  setting with a control or format character and escapes `\`, `"` and `%`
  in every systemd `Environment=` line, `PATH` included. Builds and signing still share the box
  user (ADR 0012 S3 narrowed, not closed).

- **Tree-keyed reuse tries every published candidate (#216).** When several
  commits share a tree and the proof warden lends first has no note on the
  remote, or a different one, kiln excludes it and asks again, so a published
  proof of the same tree stands instead of a gate run. Needs a warden whose
  `verify --exclude` serves the tree key (warden#443); with an older one, or
  one whose `--exclude` serves the equivalent key alone (warden#448), kiln
  does not send it and the first candidate decides (#260, #256). Every
  other refusal still runs the gate, and tree reuse refuses on a box with no
  remote. See [ADR 0011](docs/adr/0011-tree-reuse-tries-every-published-candidate.md).
- **Tree-keyed proofs, opt-in per box (#191).** `KILN_PROOF_KEY=tree` lets a
  trusted warden proof of one commit stand in for the gate of another commit
  with the identical tree, the usual case being the push to main after an
  up-to-date merge. warden decides the match (ADR 0010): tree, resolved
  policy, warden version, tools, platform, a pinned signer, a full local
  proof, no commit-scoped step, and the runner identity kiln passes. That
  identity hashes kiln's version, the gate's environment under the run's
  isolation (secret values excluded), the warden binary, the toolchain on
  PATH and the pipeline's prove and services sections, so a change to any of
  them refuses the reuse. A refusal of any kind runs the gate. A warden
  without tree proofs keeps the box on the commit key. Reuse also needs the
  proven commit's note on the remote and a warden configuration that does
  not post its own status. The `Kiln / Prove` check names the proven commit
  and the ledger records it as `proven_by`. Default behaviour is unchanged.

### Changed

- **A push to the watched ref runs its own pipeline, read at run start
  (#219, ADR 0009).** A trusted push to the watched branch, whose commit is
  on that branch's first-parent history at the remote, follows the
  `.kiln.yaml` its commit carries; its `watch:` block stays the checkout's. A
  commit without one follows the checkout's file, and one whose file kiln
  cannot read fails the run. Everything else follows the checkout's file,
  read when the run starts rather than when the process did. Every run logs
  which file governed it and why, and warns while the checkout lags the
  watched branch. `KILN_PIPELINE_FROM=operator` pins every run to the
  checkout; `commit` keeps ADR 0005's opt-in.
- **Boxes take turns for the build slot (#217, ADR 0010).** The box whose
  build started last goes behind every other box waiting at the same
  priority, and waits for another box's reservation until that box is due
  back: its tick start plus `KILN_TICK_EVERY`, which `kiln box install` now
  writes from `--every`. The yield ends as soon as another box's build
  starts, so a box that does not come back holds the slot idle at most until
  it was due. Priority is unchanged: a box's watched branch still goes ahead
  of another box's pull request.
- **Publishing builds start without earlier build state.** Each publish that
  builds an image makes a BuildKit builder of its own (`kiln-publish-*`, on
  the `docker-container` driver) and removes it when the publish ends, failed
  or cancelled. One-platform images are built on it too, then loaded and
  pushed as before. A goreleaser release that builds images gets it as
  `BUILDX_BUILDER`. A publish that can't make its builder fails; it never
  builds on the default builder. Base images are pulled by the builder, not
  taken from the engine's local store. The builder runs BuildKit pinned by
  digest (`KILN_BUILDKIT_IMAGE` names another, with its digest) and is never
  restarted by the engine. A publish holds a publish lock, beside the build
  slots, while its builder lives; a trusted run holds it for its start
  checks. A build that finds it held waits in line and keeps its place. A
  trusted run's start removes what killed publishes left, inside the lock.

- **A box that changes engine first checks the one it leaves.** `kiln box
  install` that pins another engine, and the move to a box user, ask the
  engine the box's unit named so far with the same check a trusted run
  makes, and refuse while a container there can write the box's files or
  kiln cannot look into it: once the unit names another engine, nothing
  checks that one. Containers that touch nothing of the box's do not stop
  it. For an engine gone for good, `--left-engine-gone` skips the check,
  and is refused while that engine still answers.
- **A box that moves to its own user can name the engine that user will
  start (ADR 0017).** The move's preflight refused without a Docker socket
  the box user could write, and that user only exists once the script has
  run, so a box that needs docker could not move; a second `kiln box
  install --user` after the move found no box to install. `kiln box install
  --user … --docker-host unix:///Users/_kiln-<box>/…/docker.sock` now pins
  that engine (a unix socket in the box user's home, or the default
  socket), and the preflight warns instead of refusing while it does not
  answer yet; trusted runs wait until it does. `kiln box repin
  --docker-host <socket>|none` prints the root steps that change only the
  engine of a box that has moved, and runs none of them.
- **`kiln box install --user` pins the box user's own warden key (ADR 0017).** The root script left pinning that key to the owner, by hand, in a
  root-owned unit, and until then the box re-proved every commit. The script
  now, for a box whose unit trusted warden keys, finds the box's warden
  (`KILN_WARDEN`, else `warden`) once on its `PATH` as the box user, has
  the box user read it into a copy it can read and not write, hashes that
  copy and runs it to have warden make the key (in the box's checkout, with
  only `HOME` and that `PATH`), checks warden succeeded, reads only the
  fingerprint (exactly 16 hex digits, or it stops before writing the unit),
  and pins it in the unit's `KILN_TRUSTED_KEYS` ahead of the keys the box
  trusted. It prints the fingerprint with the warden's path and SHA-256.
  The private key is never read. A box that trusted no key gets none, as
  before. To stop a box trusting a key it trusted before, remove that key
  from its unit before generating the script. `kiln doctor` now reads the
  pinned keys from the box's unit and says which is the box's own and which
  are others', by fingerprint, and warns when its own is missing.
- **A publish builds with its own caches, and without the tools' per-user
  configuration (behaviour change).** `goreleaser release`, `docker build` and
  `docker buildx build` get a fresh Go module cache, Cargo home and npm cache
  (and, on macOS, Go build cache), made after the gate and removed when the
  publish ends. Go's user env file and npm's user and global `npmrc` aren't
  read. **A release that relied on them for a private registry, proxy or token
  must now get those settings from the box's environment** (`GOPRIVATE`,
  `GOPROXY`, `CARGO_REGISTRIES_<NAME>_*`, `npm_config_registry`, or the
  project's `.npmrc` with `${VAR}`): see operating.md, *A publish builds with
  its own caches*. A publish that can't make its caches fails rather than
  using the shared ones. The worktree collector removes caches a killed
  publish left behind.

### Fixed

- **A release no longer stops halfway (#374).** A tag run from a box
  checkout whose `.kiln.yaml` differs from the tagged commit's is refused
  before anything is proved or built, naming each difference, the order
  of the images included, since publishing stops at the first failure; it used to
  build under the checkout's plan, publish what both plans shared and fail
  on an image only the checkout still named, under a tag that already
  existed. And before the first artifact is published, every image's
  Dockerfile and context are looked up in the commit's tree: a plan that
  cannot finish publishes nothing, and the run names every missing path.
  A symbolic link is followed within the commit's tree; one that ends
  nowhere, leaves the repository or loops is named.


- **A step that timed out is a failure, and one kiln can't read is unknown
  (warden ADR 0019).** A step warden stopped at its timeout (`timed_out`) is
  counted as failed in `kiln status --stats --steps` and named in a failed
  gate's reason ("step slow timed out"). A status or outcome kiln doesn't
  know is kept as `unknown` for that one word: a known `fail` beside it is no
  longer lost, and the step is shown as unknown, never as passed or skipped.
  The stats show failed and unknown counts per step, in text and JSON.
- **A failed gate is reported by the step that failed (#362).** The FAIL
  line, the box log's reason, the run record and the check named warden's
  stderr, which can hold only a warning (the deprecated `hooks:` key) while
  a test failed. They now name the failed steps, as warden's timings mark
  them, and the command's exit; with no timings, the exit and that the
  gate's output is in the box log. What warden printed stays in the box
  log, where it streams as the gate runs.
- **A gate with an advisory step keeps its step timings (#358).** warden
  0.51.0 writes `advisory` as the status and outcome of an advisory step,
  and kiln dropped the whole timings document for the unknown word. kiln
  now reads it, and `kiln status --stats --steps` counts the step as
  advisory, never as executed, passed or failed. A status or outcome kiln
  does not know loses only that word; the step's time and the other steps
  are kept.
- **A box that refuses to build says so (#351).** On 2026-12-22 every box
  on a machine refused trusted runs for two hours, rightly, after the
  operator installed a script on `PATH` during an untrusted run, and only
  the boxes' own logs said so: pull requests simply had no check. A
  refusing box now fails `Kiln / Prove` on each commit it would have
  proven that waits on it (never one it already built or that failed on
  its own merits), with the reason in general terms and what clears it.
  All of it through GitHub's API: no tool on the machine runs.
  `kiln box list` and `kiln doctor` show the refusal and since when; one
  that every box shares is said once, with `kiln box ack-tools --all`.
  Nothing is acknowledged automatically, and no guard is loosened.
- **A gate run whose note kiln pushes gets warden's status too (#355).**
  Where the commit's `.warden.yaml` turns on warden's own `status:` and
  warden could not push its note from inside the gate, the run recorded the
  note and failed, and the next tick's republish posted the status. The
  same run now publishes it, through the republish's own steps: the clone's
  fetch and push URLs checked to be the box's pinned repository, the note
  pushed and confirmed, the default branch's tip read once and given to
  `warden status publish` as its anchor, the status read back, all under one
  two-minute deadline. That saves a tick and the interim failed `Kiln /
  Prove` check. A status that does not land fails the run with the note
  out, counted as a provenance failure, so exactly one republish asks again
  before the gate does. A box that cannot ask behaves as before. A proof
  reused from another commit's tree still refuses where warden posts its
  status.
- **A republish serves repositories where warden posts its own status
  (#200).** Republishing an earlier run's signed note (#188) refused for any
  commit whose `.warden.yaml` turns on `status:`, because only a gate run
  that pushed its note posted `warden/gate`, so those repositories paid a
  full gate rerun for every failed note push. With warden v0.50.0 or later,
  the box's pinned remote and `KILN_TRUSTED_KEYS`, kiln now asks
  `warden status publish` to post the status once the note is confirmed on
  the remote. The gate run whose warden could not push records its verified
  note and pushes nothing itself; the republish pushes it, after checking
  that the clone's fetch and push URLs are the box's pinned repository, and
  the push, the post and the reads after it share one two-minute deadline.
  Warden verifies the note there again and decides the context
  from the repository's default branch, never the commit's own config
  (warden ADR 0015): from the tip kiln read from the pinned remote, given
  as `--trusted-anchor`, so both read the same commit. Kiln then reads the
  status from the forge under that same context and records it on the run. A
  status that does not land fails the run and sends the commit to the gate;
  where the forge shows success that warden did not confirm, the failed
  check says it may be stale. Kiln never posts the status itself. A box with
  an older warden refuses as before. Warden's words in the box's log no
  longer carry the user information of a URL they name, for `warden verify`
  too.
- **`prove.nox: true` scans after a gate whose note could not be
  published (#350).** When warden passed the gate but could not push its
  note, the nox scan did not run and the prove passed without it. The scan
  now runs, and a finding fails the prove.
- **On Linux, the gate of a run without secrets works again (#345).** Since
  0.14.0, Landlock keeps the clone's `.git` read-only for these runs, and
  warden registers its validation worktree there: every such gate failed,
  closed (nothing passed that shouldn't, and the confinement held). Their
  gate now works in a repository of its own: the commit's verified objects,
  the clone's object store read only through alternates, the refs and notes
  a gate reads copied in, and no credentials. The checkout reads the verified
  objects alone, and kiln takes nothing from that repository, its note
  included, so a confined same-repository pull request on Linux gets kiln's
  own check but no signed note and no `warden/gate`, and its merge's push
  runs the gate again (see docs/isolation.md). A setup that moves HEAD away from the
  commit fails the run before the gate. A symbolic ref such as
  `refs/remotes/origin/HEAD` is copied as a symbolic ref. The git
  directories a confined command may use are the ones its checkout found,
  for the gate, setup, nox and tasks alike. The clone's `.git` is unchanged
  by the run. A gate whose git is refused a worktree under `.git` is now the
  box's failure, not the commit's. macOS is unchanged.

- **`keep:` copies only regular files, and no longer stalls on a named pipe.**
  A named pipe matched by a `keep:` pattern made the copy wait for a writer
  that never came. Kept files are now opened without waiting and without
  following a link, and anything that is not a regular file is reported by
  name and skipped; the other matches are still kept. Files with more than one
  link, such as the binaries cargo puts in `target/release/`, are kept as
  before.

- **A warden killed by a signal is no longer a failed gate (#332).** When the
  out-of-memory killer, jetsam, an operator or a step of the gate kills warden
  itself, kiln recorded a failed gate. It now records that no verdict was
  reached: the check stays red but says "gate inconclusive: warden was killed"
  and names the signal, `kiln run` exits 3, and the run counts as the box's
  failure, retried with backoff and daily after 6 in a row. The step statistics
  count it as inconclusive.

- **`kiln status` says whose failure a run was (refs #194).** The ledger
  records a failed run's cause (the commit's, the box's, publication only,
  superseded), and `--json` had it, but the text said only "failed". A failed
  run now shows its cause and how the watch loop retries it, and
  `kiln status --list` shows the cause next to "failed".

- **The tree key reads the forge's push history past its first page, and
  says when it measures from history instead (#282).** kiln read only the
  first 100 entries of GitHub's repository activity for the push that
  brought a commit to its ref. A push older than that fell back to a base
  from history, as near as the commit's first parent, without a word. kiln
  now follows the activity's next pages, up to 10 (the ref's latest 1000
  changes), and only to pages on the API it was configured with, since each
  request carries its token. Past the cap it stops and measures from
  history, as when the forge cannot be asked. Every such fallback (no forge,
  no ref, the forge erring, no such push, past the cap) is now logged at
  Info with why; before, an error was logged at Debug and the rest not at
  all.

- **The fair-turn tests in `watch` no longer depend on how fast the machine
  is (#223).** `TestADeferredRevisionKeepsItsPlaceAcrossTicksAndGetsTheSlot`
  failed once in CI with the builds in the wrong order. That was the test,
  not the line: it took a's "waiting for a build slot" from an earlier tick
  as this tick's, so c joined while a was still fetching. a's kept place was
  then a reservation, which holds nobody up (#180), so c built first. a's
  place was not lost; it built next. Two clocks were left after the wait
  for this tick's line: the wait polled the log against 10 s, and the box
  meant to be waiting gave up after a 1-minute slot wait. Under load either
  could run out before the next box joined. The wait now wakes on the log's
  writes and fails when the box's tick returned without the line. A box the
  test lets into a slot it frees itself waits until the test frees it.
  Production code is unchanged.

- **The keychain timeout tests no longer depend on how fast the machine is
  (#309, #296).** Two tests failed the pre-push gate under load with nothing
  wrong in the code. One timed a hung keychain read against its 5 s deadline
  and allowed 2 s of slack; at a load of about 22 the timer fired 10 s late.
  The other ran a shell-script stand-in for `security` under the production
  5 s deadline, which a slow fork missed. The keychain lookups in credstore
  and signingkey now take their deadline from a seam that is
  `context.WithTimeout` at the same 5 s in production. The tests end it by
  hand once the stand-in is waiting, and a stand-in reached without that
  deadline fails at once, so a lookup that is no longer bounded fails the
  test in milliseconds instead of hanging it. Separate tests read the
  default deadline off the context: the real clock, 5 s after the call. The
  CLI's stand-in runs under a deadline only the test ends. No production
  timeout changed.

- **A gate failure under load with no timeout in its output is the commit's,
  not inconclusive (#304).** Kiln marked every gate rejection on an
  oversubscribed machine inconclusive and retried it, so a commit with a real
  lint finding or dependency conflict was re-proved for days and never turned
  conclusively red. 61% of the inconclusive runs on one busy machine showed no
  wall-clock symptom at all. Kiln now reads the gate's whole output, and
  nox's, each stream line by line: a rejection under load stays inconclusive
  only when a line shows a timeout, deadline, kill, signal, lost worker,
  memory or file-handle exhaustion, a refused or reset connection, or a Node
  network error (`ETIMEDOUT`, `ECONNRESET`, `EAI_AGAIN`, a socket hang up).

- **A gate the build host failed under is inconclusive, not the commit's
  failure (#298).** When the gate's output shows the disk full, the
  container runtime's disk read-only, or the docker daemon unreachable, the
  run is recorded as the machine's failure: `Kiln / Prove` stays red but
  says "gate inconclusive: the build host failed", and the commit is retried
  on the box's backoff (15 minutes, doubling to hourly) rather than after
  24 hours. A read-only path a test hits on its own stays the commit's. The
  check and the ledger name a fixed cause, never the gate's output line. A
  commit that keeps failing for the box's reasons (6 times in a row under the
  same inputs) falls back from the hourly to the daily retry.

- **Box gates run at the default QoS on macOS (#212).** The launchd units
  `kiln box install` writes asked for `ProcessType` `Background`, which
  confines the box and its gates to efficiency cores with throttled I/O and
  coalesced timers; time-bounded tests in a gate (a test with a 5 s bound on git)
  failed below the oversubscription mark and counted as real failures. Units
  now ask for `Standard`. **Boxes installed before keep `Background` until
  installed again**; `kiln doctor` names them.

- **Doctor and box install probe warden's own notes push (#204).** Where a
  commit's `.warden.yaml` sets `status.enabled`, warden pushes the note
  itself with the operator's credentials, and kiln never pushes for it; but
  doctor's probe used kiln's token, so it reported green while every gate
  ended "gate passed, provenance not published". Doctor now also dry-runs
  warden's push as warden makes it (no kiln token, no terminal, no SSH
  agent) and fails when it cannot get through; `kiln box install` warns.

- **A launchd job that exits mid-check no longer fails the sweep (#291).**
  The check for jobs the box user scheduled lists the user's launchd domain,
  then prints each job; a transient agent (Spotlight's `mdworker`) that
  exited in between printed as an error and failed the whole check, at
  random, on a busy Mac. A job that fails to print is now looked for again:
  one the domain no longer lists is skipped, and one still listed, or one
  whose domain cannot be read again, stays an error. The run's end and a
  trusted start now sweep, check scheduled jobs, then sweep again, so what a
  job started while the check ran does not survive it (#292 review).
- **The shared slots' quarantine is root's alone (#290 re-review).** A
  `.kiln-aside` that is already there is used only when it is root's own
  directory, mode 0700, and not a link; the install script stops otherwise.
  The last rename onto `queue` is pinned to `mv -fh` (`-fT` on Linux) by a
  test that plants a symlink to a directory there.
- **The root script's uniqueness step reads names and units strictly (#293
  review).** `id -u --` before every user name, so one with a leading dash
  is never an option, and a launchd unit must be a dictionary with a
  `Label`: `plutil -lint` alone accepts a bare-text string.

- **Doctor's box-user checks tell the truth (#287).** A unit doctor cannot
  read is said so, no longer reported as running as root. Boxes are grouped
  by the uid they run as, the operator's own agents included, so today's
  boxes on one login account are named together, and two names of one uid
  are caught. A uid below the login range is no longer enough to clear a
  box user: doctor re-checks what the install script does (not an
  administrator, a no-login shell, a home it owns) and that the user runs
  no other service. On Linux the login-account warning names Landlock, not
  a missing sweep. An engine whose box user is unknown is a note, not an ok,
  and the fix line quotes a directory the shell would split.
- **No two boxes share a uid (reviews of #285 and #289).** `kiln box install
  --user` refuses a user another box's unit runs as, whether named with
  `--user` or `auto`, and compares uids, not names: a second name for the
  uid (another RecordName, a duplicate UniqueID) is refused too. A unit it
  cannot read, or a unit directory it cannot list, refuses instead of
  passing. The root script checks the same by uid (`id -u`) when it runs,
  and stops on a unit it cannot read or, on macOS, parse. Doctor does not
  clear a box user whose other services it cannot read, and a symlinked home
  is not the box user's own.

- **Shared slots, hardened further (#288).** Place names in a shared line
  hash the repository and ref with a per-machine salt (root's, `_kiln`
  group, 0640, made afresh on every install) instead of plain SHA-256, so a
  user outside the group can no longer confirm a guessed repository name
  from them; every `_kiln` member reads the salt, so other boxes still can.
  kiln refuses a shared line whose salt it cannot trust, a hard-linked one
  included. The root script never follows, chmods, chowns or moves onto a
  name in the shared directory: the `queue` directory, `.seq`, `.turn` and
  `.salt` are each made as root's own temporary entry, given owner and mode
  there, and renamed over the name (`mv -fh`, `-fT` on Linux); whatever stood
  there is moved into a root-only quarantine beside the slot directory
  (`.kiln-aside`), never to a name a box could plant; and what stands under
  the name after each move is checked, or the script stops (reviews of #290).
  The line is made afresh on every install, so its reservations are swept
  once. The docs say what one box can still do to another
  there: order and timing, never integrity.

- **A trusted run no longer fails because another box was writing its git
  guard record (#263).** Every box of a user reads every git guard record
  before a trusted run, and an unreadable one refuses the run. The record
  was rewritten in place when a run without secrets started, so a trusted
  run on another box that read it mid-write failed with "unexpected end of
  JSON input": about 3% of checks in a tight loop, more under load. Records
  are now replaced whole (written beside, then renamed), and one deleted
  between the listing and the read is skipped. `KILN_GITGUARD_DIR` moves
  the records, as `KILN_TOOLGUARD_DIR` does the tool guard's. kilnd's tests
  now keep theirs in their own directory: before, they wrote them into the
  cache of the user running the suite, which every live box of that user
  reads, and failed at random under load (`TestAWebhookBuildIsBoundedByItsBuildBudget`).

- **A substituted object in the clone no longer reaches a build (#241).**
  git does not check an object's hash when it reads it, and an untrusted run
  on macOS can write the clone's objects: a planted loose file, or a pack
  whose `.idx` points an id at another object, was checked out as the
  commit's content. A checkout now gets a store of its own holding exactly
  the commit's objects, packed from the clone and indexed by `index-pack`,
  which computes every id from the bytes: a substituted object comes out
  under another id, and the checkout refuses. Every git kiln starts also has
  `core.commitGraph=false` and `core.multiPackIndex=false`, so a planted
  commit-graph or multi-pack-index cannot name another tree or object, and
  `GIT_NO_LAZY_FETCH=1`, so a promisor remote a run configured is never
  contacted (and its `uploadpack` command never run) for an object a run
  deleted.
  kiln's own reads of the clone that a trusted decision rests on now hash
  every object themselves (`gitobj`: `git cat-file --batch` supplies the
  bytes, kiln checks each against its id, from the commit down to the
  blob): the `.kiln.yaml` that governs a trusted push (ADR 0005/0009), the
  `.warden.yaml` that decides a republish, the history that excuses a task
  whose script a commit predates, the merge, parents and first-parent line
  the equivalent key checks, and a new kiln-side tree check for the tree
  key (warden compares trees as the clone shows them, so a substituted
  commit object naming the proven commit's tree would have lent a proof to
  files no gate judged). Before, an untrusted run could substitute
  main's unchanged `.kiln.yaml` blob, and the next trusted push ran its
  `run:` with the box's secrets.

- **The source-summary signer is checked against the gate's effective key
  (#252).** `kiln doctor` asked only the checkout's own `.warden.yaml`,
  so a signer inherited through `extends:` went unnoticed, and a child that
  overrode one was misread. It now asks warden which key it signs the
  checkout's gate with (`warden key show` there) and warns when the summary
  signer is warden's own key while the gate signs with an SSH key, or when
  the two SSH keys differ. `kiln watch --repos` now refuses
  `KILN_WARDEN_SIGNER=ssh`: the setting is per process, so one key would
  sign every repository's summaries. Run one box per repository instead.

- **The tree key asks warden to exclude a candidate only when warden can
  (#260).** kiln read any `-exclude` line in `warden verify -h` as tree-key
  support. Since warden#448, `-exclude` is the equivalent key's alone, and
  warden refuses it with `--proof-key tree`, so every excluding tree verify
  failed and the candidate search of ADR 0011 ended at the first candidate
  with warden's usage error. kiln now reads which keys a flag's own usage
  scopes it to ("with --proof-key tree: …", "tree or equivalent: …") and
  sends `--exclude` only for those. With today's warden the tree key does not
  exclude and says so; the equivalent key's check is per key too. Safe
  before and after: a refusal always ran the gate.

- **A process an untrusted run leaves outside its process group no longer
  outlives the run on a macOS box with its own user (#237).** A step that
  called `setsid()` escaped the group kill and could rewrite the clone after
  the git and tool guards compared. Before they compare, kiln now stops every
  process of the box user that started during the run and hangs off launchd
  rather than kiln or anything older, and lists again until none remain. A
  sweep that cannot prove that, or a kiln that died mid-run, keeps trusted
  runs out until a later sweep does. A box running as the operator cannot
  tell the run's processes from the operator's, so it does not sweep; its
  runs and `kiln doctor` say so.
  What a sweep cannot stop is covered too: the git guard keeps its hashes
  after an untrusted run and checks them before every trusted run, as the
  tool guard does, so a deferred write (a job the run scheduled) stops the
  next trusted run; and trusted runs refuse while the box user has a
  crontab, queued `at` jobs or a launchd job it loaded itself. Only kiln or
  an older process of the box user holds a process (a child of the running
  cron does not), and a pid is killed only while a fresh listing still
  shows the same process. A run that deletes its sweep record escapes the
  sweep; it stays open (#262), since sweeping without one would stop the
  other boxes sharing the box uid. A record from before the machine booted
  is dropped unswept.
  **For a box:** an operator's own edit of a watched git file (`.git/config`,
  the box user's `~/.gitconfig`) now also stops trusted runs until its
  record is deleted, as the refusal says; `kiln box install`'s own move of
  the remote to HTTPS does not. Add the box user to
  `/usr/lib/cron/cron.deny`.

- **A pull request head that keeps failing waits behind fresh work (#203).**
  A head whose runs failed for the box's reasons (a timeout, an
  oversubscribed or inconclusive gate) was re-proved hourly at the priority
  of fresh pull requests, so a box with many failing heads took as many turns
  of the machine as one with work likely to pass. From its second such run
  (a commit its gate rejected, or a superseded run, does not count) a pull
  request head now takes a place behind every fresh pull request in the
  admission line; it still builds when nothing fresher waits. The
  default branch and tags are never demoted, and a retried head still goes
  before a box's scheduled tasks (#196): the line is trunk, then pull
  requests, then retried heads, then scheduled tasks, with fixed on-disk
  values (0–3). Ships in the same release as #196, whose scheduled tasks
  briefly held the value a retried head now has. Growing the retry interval
  past an hour is left to #194.
- **A pull request head that moved on is not built, and a run of one is
  cancelled (#245).** A tick asks the remote once and then runs its jobs one
  by one, each waiting for the build slot: a pull request whose head moved
  meanwhile still built its old head and held the machine's only slot for a
  whole run whose result counted for nothing (25 minutes on one box). A pull
  request job now asks the remote again when it gets its slot, and gives the
  slot straight back when the head moved; while it runs, it asks every
  minute and a head that moved cancels the run. The run is recorded as
  `superseded`, not as the commit's failure, and backs nothing off; the new
  head is built on the next tick, and the old commit's checks are completed
  even though its run was cancelled. Only a run the check actually cancelled
  is relabelled: one that finished as the head moved keeps its record, and
  a run the git or tool guard caught keeps its tamper finding. The check asks
  the remote for the pull request's own ref, so it works while the remote's
  main is ahead of the last fetch; a remote that cannot be asked, or has no
  such ref, does not stop the build. Branch and tag builds are not cancelled.
- **Scheduled tasks and kilnd runs wait in the machine's line (#196).**
  Both skipped admission: a scheduled task ran inside the tick before any
  job, with no build slot and no load check, and a kilnd run took no slot at
  all, so a nightly full build or a webhook build competed with whatever held
  the slot. Scheduled tasks now run after the tick's builds, behind every
  build in line (a new lowest priority), holding a slot; deferred, they are
  not marked as fired, so the next tick asks again. kilnd waits like
  `kiln run`; a machine still full answers `POST /v1/run` with 503 and
  `Retry-After: 60`. A webhook build, which nobody resends, asks again every
  minute, keeping its place, for up to an hour; once admitted it has a
  full hour to build, so a build admitted late is not cut short mid-gate; a newer revision
  of its ref ends it. **Behaviour changes:** scheduled tasks now run only
  when the tick's discovery and builds succeeded (a failed tick asks again
  next tick), and a job deferred only because docker is not answering does
  not defer them.
- **A trusted vendor's notarized self-update no longer stops every box
  (#224).** Claude Code, Docker Desktop and Ollama updated themselves during
  untrusted runs on 2026-12-16 and 17, and each time every box refused
  trusted runs until `kiln box ack-tools`. On macOS an operator can now name
  the Developer ID teams to trust, with `KILN_TOOLGUARD_VENDOR_TEAMS` or
  `kiln box install --trust-vendor-team TEAMID`. A recorded binary replaced
  by that team's code under the same identifier then passes, provided:
  - the code is hardened and notarized;
  - its pages match the code directory, read from one pinned descriptor;
  - `codesign` verifies that code directory by cdhash, for the slice this
    machine runs;
  - for an app bundle, the sealed version is not lower.

  Accepted updates are logged with their team ID and recorded, and
  `kiln box ack-tools` and `kiln box status` list them. Everything else
  still refuses. Nothing changes until a team is named. Records taken by
  earlier versions refuse until they are re-taken. See
  [ADR 0014](docs/adr/0014-a-vendor-signed-update-is-not-a-planted-tool.md).
- **A gate that oversubscribes the machine by itself is no longer retried
  every hour.** Kiln could not tell load the gate caused from other work, so a
  gate whose own parallelism took the machine past `KILN_OVERSUBSCRIBED_LOAD`
  came back inconclusive and was retried every hour, recreating the load each
  time (lexora: 20 runs in 7 hours). Kiln now measures the CPU the gate's own
  process tree used. A run counts against the gate only when the machine was
  below the threshold at the start and the gate used at least half of its CPU.
  Other work's load, even when it arrives mid-gate, is retried as before.
  After 3 such runs in a row of one commit, under the same inputs, the watch
  loop rechecks the commit only once a day. The check reads "gate
  inconclusive: the gate oversubscribes the machine by itself", names the fix
  (cap the gate's parallelism) and stays red. A new commit or new inputs are
  gated again, and `kiln run` still retries by hand. `kiln status` shows the
  load and the gate's share; doctor lists the held-back heads (#211).
- **A deferred build keeps its place in the machine's line.** A watcher that
  waited its bound and deferred gave up its turn. Its next tick joined at the
  back, so an eligible pull request could be passed over tick after tick
  while other boxes took the only slot. A place now belongs to the revision
  of a ref and survives deferral, restart and a killed box as a reservation
  that holds nobody up. The default branch and release tags go ahead of pull
  requests. A newer head of a ref, newer by the ref's history, takes over the
  older one's place, and the older one is not built. The same revision asking
  again supersedes nothing, an older one yields (unless a tick just fetched it
  and nobody waits in the place, as after a rewind), and a tick that only
  reserves never displaces a build waiting. A repository whose build starts sends its other
  reservations behind the boxes already waiting, so boxes take turns. Ticks
  report `queued` with the places ahead (#180).
- **Joining the build queue no longer waits blindly on its lock.** A stopped
  process holding it delayed every join on the machine indefinitely. Every
  queue operation now gives up with its caller's context or after 10 seconds,
  whichever is first. A build that gives up still stops holding its place
  (#205).

- **A proof that could not be published is published, not re-gated (#188).**
  When a gate passed and only the push of its signed note failed, the next
  attempt ran the whole gate again; on one repository that was about 20 minutes per
  retry. The next tick now publishes the note the box holds, without a build
  slot. It does so only for a trusted, prove-only run under unchanged inputs
  whose recorded note (by object id) the box still holds and `warden verify`
  accepts as signed by a pinned key and full scope, after the tool and git
  guards,
  and only where the commit's `.warden.yaml` does not have warden post its
  own status. The note is added on top of the remote's notes and pushed
  without force. `Kiln / Prove` is posted only after the remote holds that
  same note. Anything else runs the gate on the usual backoff, and a refusal
  is recorded so it is not asked again. Runs record
  `timing` (queue, gate, publication) in the ledger.

- **A box publishes its proof notes without an SSH agent (#193).** A box
  whose remote was `git@github.com:` passed its gate and could not push
  `refs/notes/warden` under launchd ("Permission denied (publickey)") because
  the login agent did not hold its passphrase-protected key, and each failure
  reran the whole gate. `kiln box install` now moves a github.com SSH remote
  (fetch and push URL) to HTTPS, and refuses when git rewrites it back.
  Kiln's own git reaches it with kiln's token (stored, `GITHUB_TOKEN`, or a
  GitHub App installation token), given only to those commands and never to
  the gate. When warden's push fails, kiln pushes the note warden wrote in
  that run, on top of the remote's notes and never forced, unless warden posts
  its own status. `--keep-ssh` keeps SSH for a key that needs no agent.
  `kiln doctor` dry-runs the push with no terminal and no agent, flags a
  remote only the agent gets through, and never prints a URL's credentials.
  Existing boxes are not changed: see "Moving an existing box off SSH" in
  `docs/operating.md`. A personal token now needs Contents: write.

- **A box waiting for the machine's load no longer holds the build slot.**
  A build took the slot first and then waited for the load to drop, so one
  box held a 10-core Mac's only slot for 2h29m while fourteen others waited
  behind it. Builds now wait in a first-come line shared by every box and
  process of the user (`<slot dir>/queue`). The build at the head reads the
  load and takes a slot only when it can start at once. While it waits for
  the load it keeps its place and holds no slot. A box with a backlog rejoins
  at the back after each job, so boxes take turns. A high load while a
  slot is held counts as waiting for the slot, since the running build
  causes it. `kiln run` and MCP
  `kiln_run` use the same admission and now also wait for the load
  (`KILN_ADMIT_LOAD`, `KILN_ADMIT_WAIT`). A run still held at the end exits
  75 (#182).

### Security

- **A remote URL that carries a credential is refused (#288 review).** kiln
  hands a remote's URL to git, and git to its https helper, as command-line
  arguments, which every user on the machine can read. Boot now refuses a URL
  with a password, or with any user name over https (GitHub accepts a token
  there), in `KILN_REMOTE_URLS`, `KILN_REMOTE_URL` and the clone's fetch
  remote (its URL, push URL, and what `insteadOf` rewrites them to). The
  refusal names the setting and never prints the URL. `kiln doctor`,
  `kiln status` and every other command that boots report it. ssh user names
  (`ssh://git@host`, `git@host:path`) stay allowed. The box authenticates with
  its token or GitHub App, never with a URL.

- **Accepted residual: repository names are visible between boxes (#288).**
  A box on the same machine (a `_kiln` member) can learn which repositories
  the other boxes build: it can confirm a guessed name through the salted
  queue, read repository URLs in other boxes' `git` process arguments, and
  see the commit ids places wait for. That exposes names, never contents or
  credentials: a remote URL that carries a credential, which would reach
  git's argv, is refused at boot (#324). The owner accepted it
  (2026-12-22), and the threat model's B2-D2 row now records it.

- **The prove and publish checks no longer quote what a command printed
  (#307).** The gate-failed, oversubscribed, could-not-run and
  provenance-unpublished branches of `Kiln / Prove`, and a failed
  `Kiln / Publish`, showed the error's full text, which ends in the last
  lines the command wrote to stderr: raw gate output, public on the pull
  request. A passing prove check's summary could quote `warden verify`'s
  stderr, or a failed git command's, as the reason a proof was not reused.
  Every check now names the command that failed and how it exited, never
  its output, as the run ledger already did (#56), including when one error
  holds several failed commands. `warden verify`'s explanation goes to the
  box's log. Task checks still show the task's own output, by design.

- **The tree key's push base comes from the forge, not the clone (#279).**
  #276 took the last tip seen on a ref from kiln's run ledger, which lives in
  the clone, where a run on the box's uid can rewrite it: one push of a risky
  commit and a trivial one, with the ledger forged to name the risky one,
  measured only the trivial change. kiln now asks GitHub's repository
  activity for the push that brought the commit to its ref and measures from
  that push's before, which nothing on the box can write. The ledger is no
  longer read for it. Without an answer (no token, another forge, an error)
  the push is measured from history alone, as before; B2-T7's residual then
  remains for such boxes.

- **The tree key measures the push, not an empty diff (#276).** warden
  resolves the effective policy from the push diff, and kiln pinned its push
  base to the commit's merge base with the watched branch's tip (#269). On a
  polling box the tip is the commit, so the diff was empty, resolved the
  lowest-risk policy, and a push whose own change touched a high-risk path
  could borrow a same-tree proof made without the high-risk steps
  (reproduced with a real warden). The push base is now the tip kiln last saw
  on the ref (from its ledger), else where the commit's history parts from
  that tip or from the watched branch, else the commit's first parent; a
  root commit measures from the empty tree. Whatever is chosen lies below the
  commit on its verified first-parent line, so the ledger, which an
  untrusted run can rewrite, can only make the measured diff larger: a
  forged hint, or one naming a merge's other parent, falls through. A larger
  diff than the operator's gate measured refuses the loan, and the gate runs.
  Residual (threat model B2-T7): a rewritten ledger, or no record of the ref,
  measures a push of several commits from as near as the first parent.

- **Signing keys are encrypted to post-quantum recipients only (#272).**
  age 1.4 deprecates X25519: a key encrypted to a classic recipient falls
  with it, and the ciphertext is committed, so every clone keeps it.
  `kiln signing identity` makes hybrid post-quantum identities
  (`age1pq1…`, read by sops 3.11 and later), `kiln signing init` refuses a
  classic `--recipient`, and `--classic` is gone. A classic file still opens,
  so boxes keep signing, but every publish logs a warning and `kiln doctor`
  names it. `kiln signing reencrypt` moves a key to post-quantum recipients;
  a key that was ever classic is rotated instead, as the new runbook
  [docs/signing-key-rotation.md](docs/signing-key-rotation.md) describes,
  verifiers included. filippo.io/age 1.4.0, with no deprecated call left.

- **Tree and merge-result reuse no longer trust the clone's refs (#269).**
  warden judged a lent proof against the clone's `origin/HEAD` (the trusted
  anchor reuse declarations are read from) and measured the tree key's push
  diff from the clone's remote-tracking refs, which an untrusted run can
  move (warden#460). kiln now pins both: `--trusted-anchor` is the watched
  branch's tip as the pinned remote names it (fetched into the clone when
  missing, from the pinned URL), and `--push-base` is the commit's merge
  base with it, computed from hash-verified commits (no common history: no
  push base, and warden must measure from the empty tree; several merge
  bases: refused). warden must report both back as the caller's, or nothing
  is lent. Needs a warden with warden#465; with an older one the tree and
  equivalent keys lend nothing and the gate runs.

- **`kiln doctor` names a box whose docker engine is not pinned (#270).**
  Since #262 a box unit without `KILN_DOCKER_ENGINE`, which every box
  installed before it lacks, or whose `DOCKER_HOST` is not the recorded
  engine, refuses trusted runs. Doctor warns about each such box, with the
  reinstall it needs (`kiln box install`, with `--user` for a box with its
  own user), and reports each pinned engine. Run it before upgrading.

- **A trusted run waits while a container can write what it reads (#262).**
  A run without secrets can start a container detached on the box's docker
  engine, where no process sweep stops it. Before a trusted run starts,
  kiln lists the containers and refuses while one that runs, or that the
  engine can restart (any restart policy but `no`), can write the clone (or
  a directory above or inside it), the user's git configuration, a `PATH`
  directory the box user can write, or kiln's records and cache, naming the
  container: by a writable bind mount, or a local volume bound to such a
  path (`o=bind`, `device=`). Any container that runs privileged, in the
  host's pid namespace, with capabilities or devices added, or with the
  engine's socket mounted (read-only too) refuses as well: on colima and
  Lima the engine's VM mounts `/Users`. Read-only mounts and plain volumes
  do not count, and containers are never judged by when they started, so
  another box's trusted build on the same engine is not a reason to wait.
  `kiln box install` pins the engine (`DOCKER_HOST`, or the installing
  shell's current context's endpoint) into the unit as `DOCKER_HOST` and
  `KILN_DOCKER_ENGINE`; boot takes only that and never reads a docker
  context, so a run that switches the context in `~/.docker` and forces a
  restart does not move the check, which asks that engine alone through a
  docker configuration of kiln's own. A `DOCKER_HOST` that differs from the
  record refuses. **Install every box again**: a unit without the record
  refuses trusted runs. An engine the box chose (anything but the default
  socket, such as Docker Desktop's or colima's) that cannot be reached
  refuses, since a run can unlink its socket; only the default endpoint
  being down, or a box installed without a docker CLI, has nothing to wait
  for. A context `kiln box install` cannot read refuses the install, and
  any other answer kiln cannot read refuses the run. A container mounting your home directory writable
  (a dev container) now holds a box running as you until it stops, and a
  box on Docker Desktop waits while Docker Desktop is not running.

- **The git guard writes nothing through a planted link (#266).** A
  restore of a watched git file, and the guard's own record, were built in a
  temporary file that was closed, removed and written again by name, so a
  link planted at that name (by an untrusted run, in the clone's `.git`) was
  followed: the clone's config, which can hold a credential, went where the
  link pointed. Both are now written through the handle of the exclusively
  created temporary file, given their mode and synced to disk before the
  rename, and a file swapped in under the temporary name is reported, not
  taken for kiln's. `KILN_GITGUARD_DIR` must be an absolute path: boot, the
  guard and `kiln box install` refuse a relative one, which would follow the
  working directory. `kiln doctor` warns about a unit that sets one, and
  about boxes of one user whose records are in different directories: those
  boxes do not see what each other's untrusted runs plant in the user's
  global git configuration.

- **A lent proof is judged on the note object it lends (#239).** A
  tree-keyed reuse (`KILN_PROOF_KEY=tree`) or a merge-result loan
  (`equivalent`) rests on the proven commit's note object the box holds.
  warden's tree-scope checks (tree, fingerprint, runner, commit-scoped steps)
  read whatever `refs/notes/warden` named while warden ran, so a gate, or a
  process it left behind, could point the ref at a matching trusted note
  during the verify and back at an older one, whose fingerprint or runner
  differs, before and after. The loan then stood on a note whose tree scope
  was never judged. The verify a loan rests on is now pinned to that object
  (`warden verify --note-object`, warden#449): warden reads it from the
  object store, not the ref, and must name it back as `proven_note` for the
  same `proven_commit`. git does not hash-check a loose object it reads, so
  another trusted note's bytes planted under the pinned id would have been
  judged in its place: warden now reads the object once and checks its
  bytes against the id (warden#455), and kiln lends only when the verdict
  says so (`proven_note_hash_verified: true`) for the pinned object.
  **What changes for a box:** a box with `tree` or `equivalent` in
  `KILN_PROOF_KEY` needs a warden whose `--note-object` is hash-verified
  (warden#455). With an older one nothing is lent and every such run proves
  in full, saying "upgrade warden" in the prove check.

- **The source summary describes the proof the run stood on (#242).** The
  warden VSA attached to a published artifact was made at publish time from
  whatever the box's `refs/notes/warden` named then. A gate, or a process it
  left behind, could point that ref at another signed note for the commit
  between the run's decision and its publish, and the artifact carried
  warden's signed summary of a proof the run never stood on. The summary is
  now made from the exact note the run stood on (the one a skip verified,
  the one confirmed after its gate, or the remote's note accepted for it),
  staged alone in a scratch repository and re-hashed there, with only the
  run's checked ref and the pinned remote named. The run records the note as
  `proof_note`, and as `source_note` once a summary of it is attached; the
  adapter reports the note it staged, so that check catches a faulty
  adapter, not an attacker (the staging and re-hash do).
  **What changes for a box:**
  - warden reads its signer and roster from the `.warden.yaml` where it
    runs, and the scratch has none. The roster is kiln's `KILN_TRUSTED_KEYS`,
    passed as `--key`; the box checkout's `trusted_keys` no longer counts.
    The signer is warden's own key unless the box sets
    `KILN_WARDEN_SIGNER=ssh` and `KILN_WARDEN_SSH_KEY`, which `kiln box
    install` carries; a repository whose gate signs with an SSH key needs
    them, or a consumer pinning that key rejects the summary. `kiln doctor`
    warns when the checkout's gate signs with SSH and the box does not.
  - Warden signs with its own key, without a word, when it cannot use the
    SSH key it is named. Kiln refuses to start when `KILN_WARDEN_SSH_KEY`
    is not a readable file with a public key beside it as `<key>.pub`, and
    `kiln doctor` fails it and otherwise names the key's fingerprint. A
    summary signed by any other key than that one fails the publish rather
    than shipping, and so does a `warden attest` that fails or prints
    nothing on such a box (an encrypted key with no agent, say), rather
    than the artifact shipping without a summary.
  - The scratch's `.warden.yaml` is always kiln's: the signer, and no
    `trusted_keys`. A file or a link put there before kiln writes it names
    warden neither a signer nor a roster.
  - With pinned keys, kiln verifies the note before it is summarised. With
    none, the summary attests an exact but unverified note: warden reports
    it as passed and gated (and signed, when it is), never as trusted.
  - A tree-keyed reuse, whose proof is another commit's note, and an event
    whose pipeline does not route to prove now publish with no summary;
    before, both got one of whatever the ref named.
- **A checkout runs no filter driver the clone names (#238).** A filter
  driver runs a command for every path whose attributes name it, and the
  attribute can come from the trusted commit itself (`* filter=lfs`). A
  process an untrusted gate left behind could write `filter.<name>.smudge`
  into the clone's configuration after the git guard finished, and the next
  trusted run's `git worktree add` ran it with secrets in reach. Checkouts
  now add the worktree with `--no-checkout` and write its files through a git
  directory of kiln's own that reads none of the clone's or the user's
  configuration or attributes files: no driver runs, whatever its name, and
  your global `core.autocrlf` or `~/.config/git/attributes` no longer change
  the bytes a build is made of. **Git LFS:** an LFS path is now checked out
  as its pointer file, which the run's log and `kiln doctor` warn about. A
  box whose builds need the objects sets `KILN_GIT_FILTERS=lfs`: kiln then
  runs the git-lfs it pinned at boot as one `filter-process` (watched by the
  tool guard; boot refuses without one), asking the pinned remote, with no
  kiln token, so a private repository's LFS objects cannot be fetched yet.
  A blobless (partial) clone cannot be checked out this way. Residuals
  (#237): a process a gate left behind can race the private directory, and
  git that a trusted run's tools start later still reads the clone's
  configuration.
- **The repository a box acts for comes only from the operator's settings
  (#236).** Boot read it from the clone's `git remote get-url` at every
  start, and an untrusted run can rewrite the clone's remote URL, add an
  `insteadOf` rule or point `.git/commondir` at a `.git` of its own. The
  repository decides whether a pull request is a fork: a clone naming
  `attacker/kiln` had pull request N looked up there, where a fork's pull
  request in the real repository could come back as the repository's own,
  with secrets, publishing and the proof skip. It also admits webhook
  deliveries, receives Checks and proposals, and names the source in
  provenance. It is now the pinned remote's (`KILN_REMOTE_URLS`,
  `KILN_REMOTE_URL`, #220) when that is on github.com, else
  `GITHUB_REPOSITORY`; two settings that disagree name none. A non-GitHub pin
  still names the source in provenance. `kiln box list` and `--box auto` read
  a box's repository from its unit, not its clone. **Upgrade:** a box whose
  unit sets neither `KILN_REMOTE_URL` nor `GITHUB_REPOSITORY` (any installed
  before #220) names no repository: its checks are off and every pull
  request is treated as a fork until it is reinstalled with `kiln box
  install`, which records the URL. `kiln doctor` says so.
- **Every proof kiln acts on is verified as that exact note object (#213).**
  A trusted skip, the republish of a failed run's note, and a tree-keyed
  reuse ran `warden verify` against the box's `refs/notes/warden` and then
  compared the note id they read before and after. A gate can write that
  ref: pointed at another, trusted note while warden read it and back again
  afterwards, the comparison passed, and the skip, the republished note or
  the lent proof stood on an object warden never accepted. All three now
  verify the exact object they act on, as the first publication and an
  accepted remote note already did (#206, #210): staged alone in a scratch
  repository, signed by a pinned key, for exactly that commit, full scope.
  A tree-keyed reuse's tree-scope checks still read the ref, because warden
  does not yet name the note it lends (#239, since closed).
  git does not hash-check an object it reads, so a gate could also overwrite
  the note's loose object with another, trusted note's bytes, with no race at
  all. The staged note is now re-hashed and refused unless its id is the
  one named, and only a full object id is taken. Follow-ups: #241 (objects
  substituted in the clone reach builds), #242 (the source VSA reads the
  ref at publish).
- **A push or tag claimed as a fork is refused (review of #240).** A push or
  tag gets secrets, publish and the provenance skip whatever `fork` says,
  but kiln confirmed no note for a fork. A push or tag sent with
  `"fork": true` (kilnd `POST /v1/run`, MCP `kiln_run`) or run with
  `kiln run --fork` therefore skipped on an unconfirmed note and published
  with the box's secrets. It is now refused before anything runs; build a
  fork's commit as a pull request. `kiln run --sha` still resolves a
  commit-ish locally.
- **Trusted decisions ask the remote, not refs in the box clone (#220).**
  An untrusted run can write the clone's `.git`. Push and tag claims (kilnd
  `POST /v1/run`, MCP `kiln_run`), the watch's branch, tag and pull request
  discovery, which `.kiln.yaml` governs a push (ADR 0009), whether `:latest`
  moves, and `kiln doctor`'s signing-key check all read `refs/remotes/*`,
  `refs/heads/*`, `refs/tags/*` or parked pull request refs there, so a
  planted commit could be built and published with the box's secrets. They
  now run `git ls-remote` against the watched remote's URL, pinned when kiln
  starts (a GitHub remote as `https://github.com/<owner>/<repo>.git`), from
  outside the clone with no system or global git configuration, only that
  URL's protocol and a 30-second timeout. A claim builds exactly the commit
  it was checked for, never a commit-ish resolved again. The git guard now
  also restores a planted `.git/commondir`, which redirected the clone's
  whole configuration, `objects/info/alternates` and `shallow`.
  **Behaviour changes:** with no remote URL and no `GITHUB_REPOSITORY`, or a
  remote that cannot be reached, push and tag claims are refused and a
  branch build in that clone no longer moves `:latest` or the version tags
  (it publishes its `sha-` tag, and the log says why). A private GitHub
  repository is asked over HTTPS with the box's token, so a box that reaches
  one only over SSH with no `KILN_GIT_TOKEN` or GitHub App refuses its
  claims until it has one.
  **Upgrade note:** the URL comes only from the operator's settings: the
  directory's `KILN_REMOTE_URLS` entry (`kiln watch --repos`), then
  `KILN_REMOTE_URL`, then `GITHUB_REPOSITORY`. It is never read from the
  clone. `kiln box install` records `KILN_REMOTE_URL` in the unit (the
  installing shell's value, or the clone's URL read once and printed), so
  **reinstall each box** after upgrading, or add the variable to its unit.
  A box with none of them fails its watch ticks, refuses push and tag
  claims, and publishes only `sha-` tags. `kiln doctor` shows the pinned URL
  and where it came from, and warns when the clone names another.
  `kiln run --sha <commit-ish>` still resolves a branch or tag name in the
  local clone: it is the operator's own command at the box, and it makes no
  claim check. Pass a full commit id when it matters.
  The git guard also snapshots with `lstat` and restores by rename: a
  dangling symlink is a change, a config swapped for a symlink is a change,
  a restore never writes through a link, and a planted directory is removed.
  It also watches the `commondir`, `gitdir` and `config.worktree` of existing
  worktrees and the `config` of submodules. A tick asks the remote once.
  Follow-ups: #236 (`deps.Repo` is still read from the clone), #237
  (a process that leaves its group outlives the run), #238 (filter drivers).
- **A replace ref or graft in the box clone cannot change a trusted build
  (#228).** An untrusted run can write into the clone's `.git`. A replace
  ref made `worktree add`, `show` and `archive` answer with another object.
  #184 turned replace refs off with `core.useReplaceRefs=false`, and now
  `GIT_NO_REPLACE_OBJECTS=1` is set as well, and an inherited
  `GIT_REPLACE_REF_BASE` is dropped. `.git/info/grafts` was not covered by
  either: it gave a commit other parents, and on main a planted graft put
  a commit on the watched ref's first-parent line, which decides whose
  pipeline a push run uses (ADR 0009). Every git kiln starts, warden and
  goreleaser included through the environment, now runs with
  `GIT_GRAFT_FILE=/dev/null`. The git guard restores a planted
  `info/grafts`, and an architecture test keeps every git kiln runs inside
  `execx`. Real-git tests plant each kind and show the trusted worktree,
  archive digest, tree id, pipeline and history are the commit's own.
- **`kiln login`'s token store runs the keychain tools by fixed path
  (#230).** credstore ran `security` (and `secret-tool` on Linux) by name,
  so a box's PATH, which puts user-writable directories first, decided
  which binary was handed the token. A `security` planted by an untrusted
  run would have received it on the next login or trusted read. It now
  runs `/usr/bin/security` and `/usr/bin/secret-tool` only, `kiln login`
  says where a token goes by checking those paths, and boot no longer
  resolves either name from PATH. A Linux box with `secret-tool` elsewhere
  uses the `0600` file fallback, which kiln names.
- **A box's runs never reach the operator's kubeconfig (#181).** A unit with
  no `KUBECONFIG` sent every `kubectl` or `helm` a gate, task or pull request
  called to `~/.kube/config` and its current context. `kiln box install` now
  pins `KUBECONFIG=/dev/null`, and kiln gives every subprocess that value
  whatever it inherited, dropping `HELM_KUBE*` (including `HELM_KUBECONTEXT`,
  even with an opt-in), `KUBERNETES_SERVICE_*` and `KUBE_CONFIG_PATH(S)`.
  The one opt-in is `kiln box install --kubeconfig <file>`, a dedicated
  least-privilege kubeconfig outside `~/.kube` recorded as `KILN_KUBECONFIG`,
  which trusted runs use and fork runs never see. `kiln doctor` flags a box
  whose unit can reach `~/.kube` or carries a hand-added `KUBECONFIG`, and
  checks a `k8s://` signer against the box's own unit. The tree-proof runner
  identity hashes the hardened environment. This stops an accidental
  fallback, not a hostile fork: on macOS a fork's gate keeps your HOME, so
  only a separate box user or no production credentials on the account
  keep it off a cluster (ADR 0013).
  **Upgrading:** an inherited or hand-added `KUBECONFIG` is no longer passed
  to runs, including interactive `kiln` from a shell (export
  `KILN_KUBECONFIG` there). A box signing with a `k8s://` key needs `kiln box
  install --kubeconfig <file>` again, and doctor names it. Reinstalling
  without the flag drops an opt-in, and install says so.
- **A fork's gate is never signed with the box's warden key.** It runs with a
  fresh, empty `WARDEN_CONFIG_DIR`, so warden signs its note with a throwaway
  key, and it never records a tree-scoped proof (warden ADR 0010 §6).

## [0.14.3] - 2026-12-23

### Security

- **Fixes GHSA-qq8m-m3jm-rrx7 (high): on Linux, a run without secrets could
  widen its own Landlock confinement.** Affected are v0.14.0 to v0.14.2; see
  the [advisory](https://github.com/klarlabs-studio/kiln/security/advisories/GHSA-qq8m-m3jm-rrx7)
  for who is affected and what to check. This release changes nothing else.
- **On Linux, a confined command's git directories are the ones its checkout
  found.** kiln learns a worktree's git directory and the clone's common
  directory when it checks the tree out, before anything runs in it, and
  passes both to the Landlock confinement of every command of a run without
  secrets: setup, the gate, nox and tasks. It no longer reads them from the
  worktree's `.git` file at each command, and both go through the same
  home-directory check as every other grant. macOS, and Linux with
  `KILN_CONFINE=off` or without Landlock, confine nothing and are unchanged.

## [0.14.2] - 2026-12-13

### Fixed

- **Go and `golang.org/x/net` bumped for GO-2026-7052, -7051 and -7049
  (#178).**
- **kiln's release signing identity is restricted to tag pushes (#177).**
- **A tool re-linked to the same, untouched file no longer stops every box.**
  Codex's app-server daemon re-creates `~/.local/bin/codex` now and then,
  pointing at the same release. Each time, trusted runs on every box
  refused until `kiln box ack-tools`. A re-created symlink that resolves to
  the same path, where the file has the same inode, size, mtime and ctime,
  is now logged as a relink and passes. This needs a stat with an inode and
  a change time, so a platform without them still refuses. A different
  target, or a file rewritten, replaced or written through a hard link,
  still refuses. Records taken by earlier kiln versions have no resolved
  paths and refuse a relink until they are re-taken. See ADR 0007 (#173).
- **The tool guard's refusal names every record behind it.** For each record
  it gives the file, the run's directory, and the run's start and finish.
  For each change it says whether it came during that run or after it
  finished (#173).

## [0.14.1] - 2026-12-12

### Fixed

- **A GitHub App installation that grants less than kiln uses no longer
  loses every token.** 0.14.0 scoped installation tokens to kiln's five
  permissions (#146), including `pull_requests: write`. GitHub refuses (422)
  any token request for more than the installation grants. So on an
  installation granting `pull_requests: read`, every mint failed, and a box
  lost check runs, commit statuses and fork status at once; every pull
  request was held as an unknown fork. Tokens now ask for kiln's permissions
  capped at what the installation grants: never more than kiln uses, never
  more than granted. The grant is read with the App's JWT
  (`GET /app/installations/{id}`) and cached for an hour. An operation that
  needs more than the grant fails on its own, before calling GitHub, naming
  the permission, the level it needs and the level granted; for example,
  opening a task's pull request needs `pull_requests: write`. Everything the
  grant covers goes on working. `kiln doctor` warns about each withheld
  permission and what stops working without it, and fails when the grant
  can't be read. Affected: v0.14.0, boxes using a GitHub App whose
  installation grants less than kiln's set (#170).

## [0.14.0] - 2026-12-12

A security release: every finding of the threat model
([`docs/threat-model.md`](docs/threat-model.md)) and every security split of
#66 is fixed. Several fixes change what a box does without being asked, so
read the upgrade notes before rolling it out.

### Upgrade notes (behaviour changes for box operators)

kiln is pre-1.0, so these come in a minor release. None needs a
configuration change to keep a box safe; some need one to keep the old
behaviour, and two can stop trusted runs until the operator acts.

- **Fork pull requests wait for an approval** (#140). `watch.forks` defaults
  to `approved`: a fork's head builds only once an owner, member or
  collaborator approves that exact commit. Forks that built before now sit
  unbuilt. `watch.forks: all` restores the old behaviour (with a `kiln
  doctor` warning); a box with no GitHub credential builds no pull request
  it can't identify.
- **Trusted runs can refuse to start after an untrusted run** (#165, #167).
  A run without secrets that changes the git configuration a trusted run
  reads, or plants or changes a binary in a `PATH` directory the box user
  can write, now fails. Until it is dealt with, boot, push, tag and
  scheduled runs refuse with an error naming the files:
  - for git configuration kiln could not restore (kiln was killed mid-run),
    review it and delete the record the error names;
  - for binaries, run `kiln box ack-tools [--box NAME|auto | --all]`, which
    lists what it accepts. Do this only for changes you made yourself;
    otherwise remove the file and rotate the box's credentials first.
  A fork run's binary record outlasts the run, so **after any fork run, the
  operator's own `brew upgrade` or `go install` into such a directory also
  stops trusted runs until `kiln box ack-tools --all`.** See *Upgrading
  boxes* below.
- **New state directories under the user cache**: `kiln/toolguard`
  (`KILN_TOOLGUARD_DIR` moves it) and `kiln/gitguard`. Every box of one user
  must see the same tool guard directory; `kiln box install` carries the
  variable.
- **A webhook or remote push builds only the watched branch's tip, of the
  box's own repository** (#144). Deliveries for other repositories or
  unwatched branches are ignored (202); a box that can't name its
  repository ignores every delivery; a `POST /v1/run` or MCP push claim for
  an older commit is refused. A push build of a non-tip commit publishes
  only its `sha-` tag, never `:latest`.
- **GitHub App tokens are scoped to the box's repository and kiln's five
  permissions** (#146). A release that wrote to another repository with the
  box's App token (a Homebrew tap, a docs site) now fails: give that step
  its own token, as kiln's own release does with `HOMEBREW_TAP_TOKEN`.
- **One Go build cache per box**, plus an untrusted one (#142). The shared
  cache's entries are trimmed within a day; expect a cold first build per
  box, and up to `KILN_GOCACHE_MAX_SIZE` per cache rather than in total.
- **Runs without secrets are more confined.** On Linux they run under
  Landlock (`KILN_CONFINE=auto` by default; `required` refuses to run
  unconfined, `off` disables): a pull request's gate, setup and tasks that
  wrote outside their worktree, a scratch HOME and the untrusted Go cache,
  or read the box user's home, now fail. On every platform their
  environment also loses credential-file paths and any variable ending in
  `_URL`, `_URI`, `_DSN` or `_PEM`; service URLs still reach the gate.
  Same-repo pull requests get copied, not hard-linked, dependency
  directories.
- **Service containers** run with `no-new-privileges`, `--init` and
  `--pids-limit 512`. A service that needs more processes fails to start.
- **MCP `kiln_run`** checks push and tag claims like kilnd, and is refused
  while another build holds the repository.

### Upgrading boxes

After `brew upgrade --cask kiln` (or replacing the binary) on a box machine:

1. **Nothing to reinstall.** Each box's schedule runs
   `/opt/homebrew/bin/kiln watch --once` (or `poll --once`) every tick, so
   the next tick runs 0.14.0. `kiln box list` shows the boxes; a schedule
   that names a `Caskroom/kiln/<version>/kiln` path predates 0.4.1 and needs
   `kiln box install` again. Restart `kilnd` if it runs.
2. **Run `kiln doctor` in each box clone.** It checks the toolchain, says which
   confinement applies (Linux), warns about `watch.forks: all` and about
   service images not pinned by digest.
3. **Decide the fork policy.** Forks now wait for an approval; set
   `watch.forks` in `.kiln.yaml` if that is not what you want.
4. **The first upgrade to 0.14.0 needs no acknowledgement**: the tool guard
   has no records before the first 0.14.0 fork run. **Every later upgrade**
   that touches a watched directory (the Homebrew prefix, where `kiln`
   itself lives, `~/.local/bin`, `~/bin`, `~/.cargo/bin`, a Go bin
   directory) after a fork run makes trusted runs refuse. Run
   `kiln box ack-tools --all`, check that the paths it lists are the ones
   the upgrade changed, and the next tick builds. A box `PATH` without
   user-writable directories (re-run `kiln box install` from a shell with
   such a `PATH`) avoids this altogether.
5. **If a release step pushed to another repository with the box's GitHub
   App token**, give it its own token before the next tag.

### Added

- **A verification policy can pin where an artifact was built from:**
  `source.repository` (scheme, `.git` and case ignored) and `source.refs`
  (globs, any one matching), checked against the signed provenance as a
  `source origin` link (#145). Without them any gated artifact on the key
  verifies, a feature branch's included. `Checks()` says so when `refs` is
  unset, and the example policy pins both.
- **`KILN_PIPELINE_FROM=commit`: a per-box opt-in to commit-authored
  pipelines** (ADR 0005). By default, and as before, the box's checkout
  authors `.kiln.yaml`. Opted in, a run that is not from a fork follows the
  `.kiln.yaml` of the commit being built. The box logs a warning at boot and
  on every run, and a commit without a readable `.kiln.yaml` fails. What the
  box watches and schedules stays the checkout's. `kiln box install` carries
  the setting (audit H2, #131, from #66).
- **MCP has parity with the CLI.** New read-only tools `kiln_runs`,
  `kiln_boxes`, `kiln_box_log`, `kiln_verify`, `kiln_plan` and `kiln_attest`
  run their CLI command in-process, so their output and exit codes are the
  CLI's; `kiln_status` gains `box` and each task's result and kept files. A
  test fails when a new command has neither a tool nor a stated exemption
  (#160).
- **`kiln status --box NAME|auto`, `kiln box list`, `kiln box log`.** A box
  records runs in its own clone, so `kiln status` in another checkout (an
  agent's worktree) found none. `auto` reads the ledger of the box watching
  the same GitHub repository. Boxes are found by their schedule files, of
  which only the working directory is read (#160).
- **`kiln verify --bundle DIR` verifies offline** from an image saved with
  `cosign save --dir`, against a pinned trusted root: the same chain as
  online, with no registry or transparency-log access. A saved copy that
  doesn't hold the named digest is refused, as is `--bundle` without a pinned
  root (#163, from #66). MCP `kiln_verify` takes it as `bundle` (#160).
- `kiln status --json` carries each task's kept files beside the run record
  (#160).

### Security

- **Push authority is the watched branch's tip, of the box's own
  repository.** kilnd built a signed webhook push to *any* branch, and any
  repository's delivery whose commit the clone held, with push authority. A
  `POST /v1/run` push (and an MCP one) was granted for any ancestor of the
  branch, so an old commit could be rebuilt, re-signed and made `:latest`
  again. Now a delivery for another repository, or a push to an unwatched
  branch, is ignored (202); a box that can't name its repository ignores
  every delivery; and a push claim must be the branch's tip. Affected: v0.1.0
  through v0.13.0 (#144, part 1; the replayed delivery and moving tags are
  the two entries below).
- **A fork's pull request runs on the box only once a maintainer approves
  its head** (`watch.forks: approved`, the new default; ADR 0006). A fork's
  code ran as the box's user, with the box's files in reach, as soon as the
  pull request was open. Approval means an `APPROVED` review of that exact
  commit by an owner, member or collaborator, and a new push needs a new one.
  `watch.forks: all` restores the old behaviour, with a `kiln doctor`
  warning; `off` builds no forks. Affected: v0.1.0 through v0.13.0 (#140).
- **MCP `kiln_run` checks a push or tag claim against the clone**, as kilnd
  does since 0.13.0 (#130). With `KILN_MCP_ALLOW_RUN=1`, an agent could claim
  `event: push` for any commit the clone held and have it built, signed and
  published with the box's credentials. Affected: v0.1.0 through v0.13.0,
  MCP with `KILN_MCP_ALLOW_RUN=1` only. One check (`boot.CheckClaim`) now
  serves both remote surfaces (#143, split 5 of #66).
- **A replayed webhook delivery rebuilds nothing.** A captured old push
  delivery for the watched branch rebuilt its old commit, re-signed it and
  moved `:latest` back. Webhook pushes and tags now pass the same tip and tag
  check as a `POST /v1/run` claim, so every push run that can move `:latest`
  is the branch's tip. Affected: v0.1.0 through v0.13.0 (#144, part 2; #153).
- **`:latest` and version tags move only for the branch's tip.** A push
  build of an older commit (for example a local `kiln run --event push --sha
  <old>`) moved `:latest` back to it. Such a build now publishes only its
  immutable `sha-` tag and notes why. Tag builds are unchanged. Affected:
  v0.1.0 through v0.13.0 (#144, part 3; #158).
- **Git hooks and fsmonitor are off in every process kiln starts.** A fork's
  gate could write a hook (or `core.fsmonitor`) into the box clone's `.git`,
  and the next trusted run, with the operator's secrets, executed it: kiln's
  own `git worktree add`, or the `pre-push` when warden pushed its notes.
  `core.hooksPath=/dev/null` and `core.fsmonitor=false` now reach every child
  through `GIT_CONFIG_COUNT`, which outranks `.git/config`. Affected: v0.1.0
  through v0.13.0 (#141, #150).
- **Git configuration a fork's gate plants never runs in a trusted run.**
  A gate could write a filter driver, `credential.helper`,
  `core.sshCommand`, an include or `url.*.insteadOf` into the box clone's
  `.git/config` or the user's global git config, and the next run with
  secrets executed it. Every run without secrets is now watched: those files,
  and the files their includes name, are hashed before the run, and anything
  changed is restored and fails the run. A trusted or scheduled run refuses
  to start while a watch kiln could not finish shows a change, on this box
  or, for the global files, another. Only hashes are stored, under
  `<user cache>/kiln/gitguard`. Affected: v0.1.0 through v0.13.0 (#141,
  #165).
- **A binary a fork's gate plants on PATH no longer runs in a trusted run.**
  On macOS a gate runs as the box user, and the box PATH puts directories
  that user can write (`~/.local/bin`, `~/bin`, `~/.cargo/bin`, a Go bin
  directory, a Homebrew prefix) ahead of `/usr/bin`, so a gate could drop a
  `git`, `cosign`, `docker`, `warden` or `go` there for the next run with
  secrets to execute. kiln now resolves the binaries it starts to absolute
  paths at boot, and records every entry of those directories (and any
  user-writable tool outside them, such as a `KILN_WARDEN` path) when a run
  without secrets starts. A run that planted or changed one fails, and boot,
  trusted and scheduled runs refuse to start until the operator runs
  `kiln box ack-tools [--box NAME | --all]`, which the refusal names. A fork
  run's record also outlasts the run, so a later plant is seen too, and an
  operator's own `brew upgrade` after a fork run needs the same
  acknowledgement; a same-repo pull request's record is cleared when it
  finishes clean.
  `KILN_TOOLGUARD_DIR` moves the records. Affected: v0.1.0 through v0.13.0
  (#167).
- **Runs without secrets no longer write what signed builds read.** A fork's
  gate shared kiln's Go build cache with tag releases, and Go trusts its
  cache, so the gate could plant compiled outputs a release would link. A
  same-repo pull request's gate got the clone's dependency directories as
  hard links, so it could change files the next push build would use. Runs
  without secrets now use `<cache>-untrusted`, which boot claims and each
  tick trims, and get copies instead of hard links. Affected: v0.4.0 (hard
  links) and v0.9.0 (the shared cache) through v0.13.0 (#142, #152).
- **No box reads another box's Go build cache.** One cache served every box
  on the machine, so one repository's builds could feed another's signed
  release. Each box now has its own, `<base>/<key>` keyed on the clone's
  path, plus `<key>-untrusted`. The old shared entries are trimmed away
  within a day. `KILN_GOCACHE_MAX_SIZE` now applies to each cache. Affected:
  v0.9.0 through v0.13.0 (#142, #157).
- **GitHub App tokens are scoped to the box's repository.** Installation
  tokens were minted for the whole installation, with every permission the
  App had, and goreleaser gets the token as `GITHUB_TOKEN`. So one
  repository's release could write to every other repository the App was
  installed on. Tokens now name the one repository and kiln's five
  permissions, and a box without a repository mints none. Affected: v0.8.0
  through v0.13.0 (#146, #155).
- **A fork's environment also loses credential-file paths and connection
  strings**: `KUBECONFIG`, `NETRC`, `GNUPGHOME`, `NPM_CONFIG_USERCONFIG`,
  `DOCKER_CERT_PATH`, `DOCKER_TLS_CERTDIR`, `AWS_SHARED_CREDENTIALS_FILE`,
  `AWS_CONFIG_FILE` and `SSL_KEY_FILE`, plus any name ending in `_URL`,
  `_URI`, `_DSN` or `_PEM`. Service URLs are added after the scrub and still
  reach the gate (audit M4, #132, from #66).
- **Service containers run with `--security-opt no-new-privileges`,
  `--init` and `--pids-limit 512`**, and `kiln doctor` warns about a service
  image that isn't pinned by digest (audit M6, #133, from #66). Capabilities
  are not dropped: images that switch user at start, postgres among them,
  need them.
- **On Linux, every run without secrets is confined with Landlock**: setup,
  the gate, nox and tasks of a pull request can write only their worktree, a
  scratch HOME and the untrusted Go cache, and can't read the box user's
  home (`~/.aws`, `~/.docker/config.json`, an App key, kiln's token) or
  kiln's environment through `/proc`. `KILN_CONFINE=auto|required|off`
  (default `auto`); `kiln doctor` says which applies. Not covered: the
  network, the docker socket, resource limits, macOS. A required CI job runs
  the kernel tests on a Landlock kernel (audit M5, #159, split 7 of #66).
- **A remote surface can't reach the engine without the claim check.** An
  architecture test fails when a path from kilnd or MCP builds without
  `boot.CheckClaim` first, or when a new file calls the engine unclassified
  (audit H3, #162, split 5 of #66).

### Fixed

- `Run.Clone` copies a run's task results. The in-memory ledger shared them
  between the stored run and every copy it handed out (audit M2, #134, from
  #66).
- MCP `kiln_run` takes the repository lock and a build slot, as `kiln run`
  does. It is refused while another build holds the checkout, instead of
  racing that build's worktrees and ledger (audit M9, #135, from #66).
- SECURITY.md's release verification takes the version as `$VERSION`, like
  the README's. It pinned v0.1.0, so it failed for every later release, and a
  test now keeps both docs from pinning one tag (audit L1, #124, #137).
- **Build-secret ids reach the provenance.** `publish` passed them to the
  attester, but the predicate had no field for them, so the documented
  `externalParameters.secretIds` was never written (audit M8, #136, #126).
- **`kiln status` lists each task's result and its kept files**
  (`.kiln/runs/<run>/<task>/…`), as the docs promised (audit L9, #136, #126).

### Changed

- CI enforces coverage floors for the trust-critical packages
  (`.coverctl.yaml`); an architecture test keeps every one of them floored
  and the gate on (audit L5, #164, from #66).

## [0.13.0] - 2026-12-11

### Security

- **kilnd: a `POST /v1/run` caller could claim `event: push` or `tag` for any
  commit in the box's clone**, and that commit was built, signed and published
  with the box's credentials. Affected: v0.1.0 through v0.12.0, kilnd only.
  Fixed in 0.13.0: kilnd grants a push only for a commit on the branch the
  ref names, and a tag only when the tag names the commit; otherwise 403, or
  400 when the claim can't be checked (#130).
- **kilnd: a `POST /v1/run` pull request with no number ran as same-repo**,
  with the box's credentials, unless the caller sent `fork: true`. Affected:
  v0.1.0 through v0.12.0, kilnd only. Fixed in 0.13.0: it runs as a fork,
  as `kiln run` and MCP already did. The number is also read from a
  `refs/pull/N/head` ref (#129).
- **Every scheduled task got the box's credentials**, not only a task that
  opens a pull request. Affected: v0.1.1 (the first release with scheduled
  tasks) through v0.12.0. Fixed in 0.13.0: only a task with `pull_request:`
  gets them, for itself; no scheduled task gets the provenance-skip bit
  (#128).

Upgrade to 0.13.0. If kilnd was reachable by anyone else, also rotate
`KILN_TOKEN`.

### Added

- **`kiln app create [--org X] --key-file P`: register your own GitHub App.
  Experimental:** it has not yet completed a round trip against github.com.
  It uses GitHub's App manifest flow from a one-shot page on 127.0.0.1 and
  creates a private App with exactly kiln's permissions (checks, statuses,
  contents and pull requests write; metadata read) and no webhook. The
  redirect must carry the random state kiln sent. The private key is written
  to a new 0600 file and never printed. The command prints
  `KILN_GITHUB_APP_ID`, `KILN_GITHUB_APP_KEY_FILE` and the install URL (ADR
  0004, #118).

### Changed

- **A task's `pull_request.branch` must be under `kiln/`**, and may not be the
  watched branch or the proposal's base. The branch is force-pushed, so a
  `.kiln.yaml` naming `main` could rewrite it. The config now refuses to
  load, and the task runner refuses again before any push (#120).
- An empty `pull_request.base` targets the watched branch (`watch.ref`), not
  the forge's default branch. Boxes that watch the default branch see no
  change (#120).
- kilnd admits one `POST /v1/run` at a time. A second caller gets 429 instead
  of queueing behind the repository lock. Webhooks are unchanged (#129).
- Scheduled tasks see `KILN_EVENT=schedule`. It was empty before, although the
  ledger already recorded the run as `schedule` (#128).

## [0.12.0] - 2026-12-10

### Added

- **Admission: a box waits for the machine's load before a gate starts**
  (ADR 0003). With its build slot held, a `kiln watch` / `poll` build reads the
  load per core. At or above `KILN_ADMIT_LOAD` (default `2`; `0` disables) it
  waits, logging the load, the threshold and the bound, for up to
  `KILN_ADMIT_WAIT` (default `10m`). Still loaded at the end, it is deferred to
  the next tick like a full machine: nothing is recorded against the commit.

### Fixed

- **A gate that fails on an oversubscribed machine is retried, not held
  against the commit** (ADR 0003). Kiln reads the machine's load while the gate
  runs. A gate rejection while the load peaked at or above
  `KILN_OVERSUBSCRIBED_LOAD` per core (default `3`; `0` disables) is reported as
  "gate inconclusive: the machine was oversubscribed". It stays red, and is
  recorded as the box's failure, so it is retried in 15 minutes rather than
  settled against the commit for 24 hours. armada #251 failed its gate at load
  69.8 on 10 cores and passed at load 3.

### Changed

- **Built with Go 1.27** (go1.27.4): the release binaries, CI and the image's
  build stage, together. The image alone would have moved (Dependabot #109)
  while every test still ran on 1.26; a test now fails when the two disagree.
  The minimum stays Go 1.26. CI lints with golangci-lint v2.15.0; the
  shared default, v2.12.2, refuses a go1.27 toolchain.

## [0.11.0] - 2026-12-08

### Added

- **`kiln verify` works against a private transparency log**: `--trusted-root`,
  or `signature.trustedRoot` in a policy. Without it, an artifact signed into
  your own Rekor failed with "0 < 1"; the refusal now names the fix.
- **Artifact-key rotation** (ADR 0001): a policy lists `signature.keys`, or
  `--key old.pub,new.pub`; any listed key may have signed and the report names
  the one that did. The procedure is "Rotating the signing key" in
  `docs/operating.md`.
- **`scripts/e2e-verify-chain.sh`**, run in CI: real warden and kiln build and
  sign into a private Rekor, and a container with only kiln and cosign
  verifies it, and refuses unsigned, moved-tag and wrong-builder images, 10/10.
- The README starts with a verification anyone can run without a build box.
- **A private transparency log.** `KILN_COSIGN_SIGNING_CONFIG` and
  `KILN_COSIGN_TRUSTED_ROOT` point every signature and attestation at your own
  Sigstore instance instead of the public log. Both or neither, refused at boot
  otherwise; `kiln doctor` says which log a signature goes to, which it did not
  before even for keyed signing.
- **`kiln box install` carries kiln's settings into the schedule**: the signing
  key reference, the private log, `KILN_TRUSTED_KEYS`, the GitHub App, the
  limits, `DOCKER_HOST`. A box installed from the README used to get `PATH` and
  nothing else, and signed keyless: a browser prompt nobody answers. Tokens and
  a non-empty `COSIGN_PASSWORD` are never written into the unit.
- **`kiln init` writes `prove.setup` from the lockfile** it finds (npm, pnpm,
  yarn, uv), adds `/.kiln/` to `.gitignore`, and names `warden init` as the
  next step when there is no gate.
- **`examples/chain/`**: Warden → Kiln → RollOps on one machine, against a local
  RollOps, with a registrar that verifies before it registers (ADR 0002,
  accepted) and a third-party transcript.
- `kiln verify --json` reports `sourceRepository` and `sourceRef` beside
  `sourceCommit`.

### Changed

- **Go 1.26 is now the minimum**, built with go1.26.11. The fixed x/net and
  otel releases declare `go 1.26.0`, so the floor could not stay at 1.25.

### Fixed

- **A GitHub Actions provenance reads right in `kiln verify`**: its ref is
  reported, and the source-gate line says what would check the commit.
- **warden's exit 4 is no longer read as "the gate failed".** warden 0.33.1+
  exits 4 when the gate passed but its note could not be published, including
  in a repository with no remote at all, so the README's first `kiln run` on a
  fresh repository went red, a same-repo pull request whose note push failed
  was charged to the commit and retried daily, and a fork's gate could never
  pass. Kiln now treats 4 as a passed gate and applies the #79 check: no
  remote or a fork passes, a remote without the note fails as "provenance not
  published" on the box's backoff.
- **`kiln doctor` warns about a repository with no `.warden.yaml`**: the gate
  then runs only warden's credential scan and `Kiln / Prove` goes green with
  no tests run.
- **A gate that could not run names `prove.setup`** when none is configured.
- **The `services` example no longer trips the gate's secret scan**: it used
  `POSTGRES_PASSWORD: test`, which `warden init`'s nox step fails as a
  hardcoded password.
- **A passing gate whose note never reached the remote no longer stalls the
  pull request** ([#79](https://github.com/klarlabs-studio/kiln/issues/79)).
  warden exits 0 when its notes push fails and then never posts `warden/gate`;
  kiln recorded the run as built, and every later tick skipped the commit as
  "already built". Kiln now confirms the note is on the remote before a trusted
  run counts. If it is not, `Kiln / Prove` fails with the reason and what
  happens next, nothing is published, and the box retries on its backoff — and
  the retry re-runs the gate instead of trusting the box-only note, so warden
  publishes it and posts its status. See "Provenance not published" in
  `docs/operating.md`.
- **`kiln watch` says `wait`, not `skip … (already built)`, for a commit held
  back by a failure**, with the retry time. The backoff line is logged at info.
- **Provenance names the source repository on any remote, not only GitHub**
  (ADR 0002, finding 2). A box on GitLab or a self-hosted server recorded no
  repository, so no release could be created from its artifacts. An http(s) or
  ssh remote is now recorded as `git+https://host/path` or
  `git+ssh://host/path`, with any credential in the URL dropped; a local path
  still records none. `kiln doctor` says which.
- **An attestation with no builder id is refused as having none**, not as
  "built by an unrecorded ref".
- **`make release-check` passes again.** `examples-check` parsed every
  `examples/*.yaml` as a pipeline, so the verification policies failed it; it
  now checks policies with `kiln doctor --policy`, as CI's Examples job does.

### Security

- **Dependency advisories fixed.** `golang.org/x/net` v0.58.0 → v0.63.0
  (GO-2026-6603, -6610, -6611, -6612, -6617, -6860, -6866),
  `go.opentelemetry.io/otel` v1.45.0 → v1.48.0 (GO-2026-6974, -6975,
  GHSA-q7gw-24fr-5p69), `github.com/gorilla/websocket` v1.5.3 → the fixed
  upstream commit (GO-2026-6278; no tagged release carries the fix yet).
  `govulncheck` now reports none.
- **`go.opentelemetry.io/otel/sdk` v1.45.0 → v1.48.0** (GO-2026-6974,
  GHSA-q7gw-24fr-5p69). Not linked into kiln, so `govulncheck` never reported
  it, but it is in the module graph and a scanner reading `go.sum` does.

## [0.10.0] - 2026-10-31

### Added

- **`prove.setup` installs each commit's own dependencies.** A script run by
  `sh -c` in the worktree before the gate, under the gate's environment —
  `npm ci`, so a pull request that changes its lockfile is gated against its
  packages rather than whatever the box's clone last installed. A failing setup
  reports the gate as not run. Forks run it scrubbed, which makes a Node fork's
  gate possible at all.

### Fixed

- **`kiln run --ref refs/pull/N/head` resolves the pull request.** Without
  `--pr` kiln could not look the PR up, so a same-repo pull request re-run by
  hand was gated as a fork — no dependencies, no provenance skip. The number is
  now read from the ref; a ref and a `--pr` that disagree are refused. `--pr`
  is listed in `kiln --help`.

## [0.9.2] - 2026-10-31

### Fixed

- **Same-repo pull requests get their dependencies.** `prove.materialize` was
  honoured only for runs trusted with secrets, so a same-repo PR's gate never
  saw `node_modules` and every Node repository's PRs failed with "vitest:
  command not found" — contrary to the docs, which said same-repo PRs were
  unaffected. They now get the entries named `node_modules` or `.venv`, and
  nothing else from the list; forks still get nothing.

## [0.9.1] - 2026-10-30

### Changed

- **The Homebrew cask no longer warns on install.** It clears the quarantine
  flag with an install step instead of the `postflight` Homebrew deprecated.
  Releases are built with goreleaser 2.19.0.

## [0.9.0] - 2026-10-30

### Added

- `kiln watch` checks the box before building. Below `KILN_MIN_FREE_GB` free
  disk (default 5, `0` disables) a tick builds nothing and exits 69; while the
  docker daemon does not answer, jobs that build an image or start a service
  are deferred instead of failed. Neither is recorded against a commit, so a
  full disk no longer turns into hundreds of failed runs.

- **A machine-wide limit on concurrent builds.** `KILN_MAX_PARALLEL`
  (default `1`; `0` disables) bounds how many builds run at once across
  every repository and kiln process on a machine. Eight box agents ticking
  together on one Mac had driven it 11.8 GB into swap and failed builds with
  "no space left on device", blamed on the commits. Each build now takes a
  `flock`ed slot under the user cache directory (`KILN_SLOT_DIR` moves it),
  released by the kernel if the process dies. A watch tick that finds every
  slot taken waits up to 15 minutes, then defers the job to the next tick —
  exit 0, nothing written to the ledger, no backoff. `kiln run` waits the
  same time, then exits 75.

- **Box builds get their own, bounded Go build cache**. The gate, tasks
  and goreleaser releases used to share the operator's cache, and
  `go test -race` on every commit grew it by ~35 GB in twelve hours until an
  external script trimmed it. Kiln now runs them with `GOCACHE` set to
  `<user cache>/kiln/go-build` — fork pull requests included, alongside the
  scrubbed environment — and each watch tick removes entries unused for 24h,
  then evicts least-recently-used entries older than an hour until the cache
  is under `KILN_GOCACHE_MAX_SIZE` (default `10GiB`), logging what it freed.
  `KILN_GOCACHE` picks another absolute path or `off`; a `GOCACHE` already
  set in kiln's environment is respected and nothing is trimmed. The trimmer
  only touches a directory kiln claimed with a `.kiln-go-cache` marker, so it
  can never be pointed at the operator's own cache.

### Changed

- **A commit that fails on its own merits is no longer re-run every hour.**
  Each failed run records whether the commit (gate rejected, task failed) or
  the box (missing toolchain, lock, timeout, network) was at fault, and the
  fingerprint of kiln, tool versions and pipeline it ran with. The watch loop
  retries a commit failure as soon as that fingerprint changes and otherwise
  daily; box failures keep the 15m → 1h backoff. On a real box a handful of
  stale pull requests and old tags were re-gated ~24 times a day each.

- **A tick fetches only the open pull requests.** GitHub keeps
  `refs/pull/N/head` for every pull request ever opened, and the wildcard
  fetch brought all of them down every tick for discovery to discard — one
  box logged `skipped closed pull requests count=372` against a single build,
  every thirty minutes. When GitHub answers which pull requests are open, kiln
  now asks first, fetches just those heads in one batched `git fetch`, and
  deletes the parked `refs/kiln/pr/*` of pull requests that have closed, so
  the local namespace stops growing. Without an answer — no token, an API
  error, a non-GitHub remote — the wildcard fetch, fork handling and baseline
  fallback are unchanged. A new box's baseline still records every pull ref
  on the remote, so a token that later lapses does not replay closed ones.

- `KILN_GITHUB_APP_INSTALLATION_ID` is optional. Without it, kiln asks GitHub
  which installation of the app covers the repository, so one box can watch
  repositories in several organisations.
- A credential that cannot see the repository at all now produces one
  `github disabled for this repository` error naming what to grant, and kiln
  stops calling GitHub for the rest of that tick. Before, every pull request
  listing and check run logged its own 404 warning: 913 on one box.

### Fixed

- **A stopped task cleans up after itself.** A cancelled or timed-out
  command used to get SIGKILL, so a task script never ran its EXIT trap, and
  whatever it had started kept running. On a real box that left seven
  `docker compose` stacks of an e2e task up for days. Every command now runs
  in its own process group; stopping it sends SIGTERM to the whole group,
  allows a minute to clean up, then kills whatever is left. Background
  processes a finished command leaves behind are killed too.

- **Old tags are no longer rebuilt.** A failing tag was never silenced by a
  success, so the backoff only spaced its retries out: one box retried
  `v0.0.0`, `v0.1.0` and `v0.2.0` about seventy times each, long after newer
  releases had shipped. `kiln watch` now judges each major line on its own,
  and builds a version tag only while it is newer than the newest release of
  its line that shipped (a succeeded run in the ledger, or the box's baseline)
  or is the newest version tag of its line. A backport such as `v1.9.5` cut
  after `v2.0.0` is still built. Versions are ordered by semver precedence,
  pre-releases included; tags that are not versions are built as before.
  `watch.superseded_tags: true` restores building every tag.

- **The box log no longer grows forever.** launchd and systemd append a
  box's output to `.kiln/box.log` and never rotate it; one box reached 14 MB.
  Each `watch` and `poll` tick now starts by rotating it once it passes
  5 MiB, keeping `box.log.1` to `box.log.3`. The file is copied and then
  truncated in place, because the init system holds it open in append mode
  and a rename would send the rest of the tick into the rotated copy. The
  path is derived from the repository rather than the unit, so boxes
  installed by older releases are covered on upgrade without
  `kiln box install`. A failed rotation is logged and never fails the tick.

- **A task whose script the commit predates is not applicable, not failed.**
  A box builds every open pull request, including ones branched before the
  pipeline started calling `scripts/ci/build.sh`; around 400 box runs failed
  with `exit 127` that way, each a red check and an hourly retry for a commit
  that can never grow the file. kiln now records such a task as not
  applicable: the ledger marks the task `not_applicable`, the run does not
  fail (exit 0) and the commit is not retried. The check stays red on
  purpose, titled `not applicable: this commit predates <path>` and telling
  the author to rebase or drop the task: a `skipped` or `neutral` conclusion
  satisfies a required check, which would let a pull request based on an old
  enough commit merge without the check ever running. Only
  a path written in the task's `run`, relative and inside the worktree, not
  gitignored, and absent from the commit's entire (non-shallow) history
  qualifies — a pull request that deletes the script, a missing tool on
  `PATH`, or missing dependencies still fail. The warden gate is unchanged:
  warden already reports a missing command as a toolchain problem (exit 78).

## [0.8.0] - 2026-10-17

### Added

- **GitHub App credentials.** `KILN_GITHUB_APP_ID`,
  `KILN_GITHUB_APP_INSTALLATION_ID` and `KILN_GITHUB_APP_KEY_FILE` make kiln
  mint short-lived installation tokens instead of holding a personal token,
  renewing them before expiry, so `kilnd` and `--every` loops keep working
  past the hour. The key is a file, not a keychain item, so upgrading kiln
  no longer cuts a box off from its credential. Partial configuration is
  refused at boot; `kiln doctor` reports which credential is in use.

### Fixed

- **A keychain that refuses an upgraded kiln is reported, not hidden.**
  macOS ties keychain access to a binary's signature, and an ad-hoc signed
  kiln is a new binary after every `brew upgrade`. The stored token was then
  refused, boot discarded the error, and a box logged only "no github token"
  while treating every pull request as a fork. kiln now tells "nothing
  stored" apart from "stored but refused" and logs the remedy: run
  `kiln login` again, or set `GITHUB_TOKEN`.

- **kilnd logs why a run failed.** The daemon has no terminal to stream to,
  so a run's output was discarded and a failed build logged only the gate's
  exit status. It now keeps the last 16 KiB of each run's output and logs it
  as `output_tail` on the `run failed` entry.

## [0.7.1] - 2026-10-14

### Fixed

- **`kiln watch` and `kiln poll` stream run output.** The watcher handed the
  engine no output writer, so everything a gate or a build printed was
  discarded and a failing job on a box logged only `exit 1`. Watch runs now
  stream to the same output `kiln run` uses, and `--quiet` still silences it.

## [0.7.0] - 2026-10-10

Build arguments that carry the commit and the release version, without
giving up reproducibility.

### Added

- **Commit-derived build arguments.** `publish[].args` values may reference
  `${kiln.sha}`, `${kiln.short_sha}`, `${kiln.version}` (semver of the tag being
  built, no leading `v`) and `${kiln.ref}`, so an image can carry its revision
  and version without hand-bumping `.kiln.yaml`. They are derived from the
  commit, not the environment, so builds stay reproducible. Unknown
  `${kiln.*}` names fail at load; `${kiln.version}` on a non-tag ref fails the
  plan. The resolved values are what docker receives and what the provenance
  records.

## [0.6.0] - 2026-08-29

A private key that reached the ledger, a form of key storage doctor called
safe, and a way to build against a private dependency without publishing the
credential.

### Added

- **Build secrets, for images whose dependencies are private.** An image that
  fetches a private dependency needs a credential to do it, and there was no
  way to supply one. `args` is not that way: a build argument is recorded in
  image history, so a token in one ships with the artifact.

  ```yaml
  publish:
    - kind: image
      image: ghcr.io/acme/web
      secrets:
        node_auth: env://NODE_AUTH_TOKEN
  ```

  Each entry becomes `--secret id=<key>,env=<VAR>`. BuildKit keeps the value
  out of the image and its history by construction, and kiln sets
  `DOCKER_BUILDKIT=1` for any build that uses one, since `--secret` is a
  BuildKit flag and an older daemon would fail on an unknown argument.

  This is not the passthrough `args` refuses. That rule protects
  reproducibility — a build argument changes what goes *into* the image, so
  sourcing one from the box would make the artifact depend on something the
  commit does not record. A secret is permission to *fetch* what the commit
  already pins, and never enters the image. `env://` only: a literal would be
  a credential committed to the repository, a path would tie the pipeline to
  one box's layout.

### Fixed

- **`doctor` called `env://` remote, and it is not.** Any `KILN_COSIGN_KEY`
  containing `://` was reported as "the private key never sits on this box".
  True for `awskms://`, `gcpkms://`, `azurekms://`, `hashivault://` and
  `k8s://`. False for `env://`, where cosign reads the key out of this
  process's environment — so the one remote-looking form that is not remote
  was the one being called safest.

  It matters past the wording: material in the environment is inherited by
  every child kiln spawns unless the isolation policy scrubs it, and an
  operator choosing between forms was told they were equivalent. The same
  grouping also skipped the `COSIGN_PASSWORD` warning for `env://`, so the
  unattended hang doctor exists to predict went unreported for that form.
  `k8s://` now names where its passphrase comes from — the secret's own
  `cosign.password` field — because cosign does not consult
  `COSIGN_PASSWORD` there and a secret carrying it under another name fails
  with a bare "decryption failed" that reads like a wrong key.

### Security

- **`KILN_COSIGN_KEY` holding key material was a disclosure, not an error.**
  Setting it to the contents of a private key rather than a reference is
  operator error, and kiln turned it into a leak. cosign treated the PEM as a
  filename, failed with "file name too long", and kiln wrote the failing
  argument into the retry warnings, the publish error, stderr, and the error
  field of the run record in `.kiln/state.json` — a git-tracked file, one
  `git add -A` from committing a private key.

  Boot now refuses a value beginning with a PEM header, or its base64 form,
  which is how a key arrives from a secret store. That happens before the
  logger exists and before anything is handed to a subprocess, so the material
  never becomes data kiln holds; the message names the four forms that do work
  and deliberately does not quote the value back. Behind it, `Cmd.String`
  redacts material in every rendered command, covering callers that do not go
  through `Load`. Only material is redacted — a path, a KMS URI and a
  `k8s://` reference still render, because they are what makes a failure
  legible.

- **The ledger recorded what the command printed.** `.kiln/state.json` is
  git-tracked and keeps one error string per failed run, forever. `Run.Fail`
  stored `err.Error()`, and `ExitError.Error()` appends the last five lines of
  the failing command's stderr — so the ledger accumulated whatever any tool
  kiln shells out to happened to print. That is how key material reached it,
  and the same shape carries a registry token out of a docker error or a
  connection string out of a migration.

  `ExitError` gains `Summary()`: the failure without the subprocess's own
  words. `Error()` keeps the stderr tail, because a person reading a terminal
  needs it; `Summary` is for the places that *keep* text rather than show it.
  Nothing diagnostic is lost — commands already stream stdout and stderr to
  the run's output writer as they go. The ledger now records

  ```
  warden gate failed: warden run pre-push --attest-only: exit 1
  ```

  and a token printed by that command appears nowhere in `state.json`.

## [0.5.0] - 2026-08-29

Provenance for artifacts kiln did not build, contents alongside origin, and a
verifier that can explain itself.

### Added

- **`kiln attest` — provenance for a build kiln did not run.** The
  verification half already worked for anyone: `kiln verify --policy` names
  allowed builders and reads the attestation off the artifact, and the shipped
  policy example lists a GitHub Actions identity beside kiln's own. The
  producing half did not. A GitLab or Jenkins pipeline could emit SLSA
  provenance, but not the two fields that make the chain worth verifying — the
  commit the artifact was built from, and a source gate's verdict about that
  commit.

  ```bash
  kiln attest --subject app@sha256:… --commit "$CI_COMMIT_SHA" \
    --repo acme/app --builder "https://gitlab.com/acme/app" \
    --gate warden --gate-reproved > predicate.json
  cosign attest --predicate predicate.json \
    --type https://slsa.dev/provenance/v1 app@sha256:…
  ```

  `--builder` is required rather than defaulted, and `sourceGate.verified` is
  stated by the caller rather than assumed. Both used to be hardcoded to
  kiln's own answer — correct while kiln was the only producer, and a lie the
  moment anything else is, because the builder id is exactly what a verifier
  pins its trust on and a pipeline that ran no gate would have emitted a
  verdict claiming one passed.

- **`publish[].sbom` attaches a CycloneDX inventory to the digest.** Off by
  default. Provenance says where an artifact came from and nothing about what
  is inside it, which is the question an incident opens with. Both
  attestations hang off the same digest, so a consumer joins them with cosign
  alone — no clone, no build system, no kiln.

  No new toolchain: `nox scan --format cdx` already emits CycloneDX and kiln
  already shells out to nox for `prove.nox`. A scan that fails, or that exits
  0 having written nothing, fails the publish. `doctor` states the scope —
  the source tree's declared dependencies, not a distro base image's own
  packages.

### Fixed

- **A refusal said `0 < 1` and threw the explanation away.** cosign declined
  a signature with "not enough verified log entries from transparency log:
  0 < 1"; `condense()` kept everything after the last `": "`, which is the one
  fragment that means nothing alone. kiln refused correctly, exited 2, and
  gave the operator nothing to act on. A tail carrying no letters now keeps
  its clause.

- **The README's verification command failed on every release after v0.1.0.**
  The certificate identity was hardcoded to that tag, so following the
  instructions verbatim produced `failed to verify certificate identity` on a
  release that verifies perfectly — an error indistinguishable from a forged
  artifact, produced by the project's own documentation.

- **The README said RollOps does not verify deployed images.** It has since
  19 August: signature, SLSA provenance with builder pinning, and the source
  gate joined to the commit the artifact was built from, enforcing before
  apply. What was true was the measurement — an unconfigured daemon deploys
  whatever Git points at — reported as a missing capability, which is a
  different claim.

### Testing

- **`scripts/e2e-verify.sh` runs kiln against real cosign on every PR.** Every
  unit test of the verify path scripts cosign with a fake, which proves
  "given cosign says X, kiln concludes Y" and cannot prove "cosign, run with
  kiln's arguments, says X". It found the `0 < 1` defect on its first run.

### Security

- **Releases were built with a Go toolchain fourteen patch releases behind.**
  CI resolves the toolchain from `go.mod`, and `setup-go` reads the `go`
  directive as an exact version — so every build used `go1.25.0`. `kiln 0.4.1`
  reports it under `go version -m`.

  govulncheck has been reporting this across the fleet and nobody could see it:
  the failing step's log is not retrievable, so the findings only appear in the
  check's annotations. They are all reachable call paths into the standard
  library — `net/url`, `html/template`, `crypto/tls`, `net/http` — fixed in
  `go1.25.13`.

  A `toolchain` directive fixes the artifact rather than silencing the check.
  The `go` directive stays at `1.25.0`, so nothing importing this module has
  its floor raised; the Go command builds with `go1.25.14` everywhere,
  including a developer's laptop.

## [0.4.1] - 2026-08-24

### Changed

- **The release workflow runs the test suite in the environment CI runs it
  in.** `release.yml` grants `id-token: write` so cosign can sign keylessly,
  and a workflow-level permission reaches every job — which sets
  `ACTIONS_ID_TOKEN_REQUEST_URL`, a variable CI never sets. A test that reads
  the ambient environment therefore passed locally, on pull requests and on
  `main`, and failed only once a tag was pushed. That is the worst moment to
  find out, and it cost two tags: `v0.3.0` and `v0.3.1` are tagged with no
  release attached.

  The suite now runs in its own job that overrides permissions down to
  `contents: read`, with the release job depending on it. The tag's own commit
  is still tested — a tag can be moved, and that is the last check before
  artifacts exist that anyone will trust — but in the same environment that
  vouched for it on `main`.

  A test asserts it, because the alternative is a comment in a YAML file that
  nothing reads.

### Fixed

- **`brew upgrade` locked every box out of its own token.** `kiln login` put
  the running binary on the keychain item's trusted-application list after
  resolving it through `EvalSymlinks` — under Homebrew,
  `Caskroom/kiln/<version>/kiln`. Upgrading deletes that, so the next build is
  not on the list, and a background schedule cannot read the token: it needs an
  approval dialog it has no way to answer. The box then runs credential-less,
  which means no commit statuses and every pull request treated as a fork,
  announced by one `warn` line.

  This is the same mistake as the launchd plist, in a second place, so the
  answer now lives in one place — `binpath.Stable`, used by both. The access
  list names the path the package manager repoints, and the resolved binary as
  well when they differ.

## [0.4.0] - 2026-08-23

### Added

- **`prove.materialize`, so a box can gate a Node project at all.** A gate runs
  in a disposable worktree and `node_modules` is gitignored, so it was in the
  clone and never in the checkout. Every Node repository's gate failed with
  `vitest: command not found` — while passing by hand in the clone, which
  reads as flakiness rather than a missing file. Go repositories never noticed,
  because their dependencies come from the module cache, which is global.

  ```yaml
  prove:
    from: warden
    materialize: [node_modules]
  ```

  Entries are hardlinked from the clone into the worktree before the gate
  runs, never over a path the commit itself provides, and a named directory
  that is absent is skipped rather than failing the run.

  **A fork materialises nothing.** The list is read from the commit being
  gated, so on a pull request its author wrote it; `materialize: [".env"]`
  would otherwise hand a stranger whatever sits beside the operator's clone,
  inside code kiln is about to execute. It is governed by the same bit as
  registry and signing credentials, so a fork's gate fails with "could not
  run" — which is the honest outcome, and means a Node repository still cannot
  be gated on fork pull requests.

### Fixed

- **`kiln box status` reported a healthy box while the schedule was dead.**
  The check added in 0.3.5 stat'd the binary kiln was running rather than the
  one the installed unit names. After an upgrade those differ — the running
  one is fine and the scheduled one has been deleted — which is precisely the
  case it existed to catch, so it reported "last tick wrote ..." about a box
  that had not run since.

  It reads the program out of the unit now, anchored on the
  `ProgramArguments` key: scanning for the first `<string>` in a plist returns
  the *label*, which is not a file, so the check appeared to work while naming
  the wrong thing.

## [0.3.5] - 2026-08-23

### Fixed

- **`brew upgrade` silently stopped every installed box.** `kiln box install`
  resolved the running binary through `EvalSymlinks` and wrote the result into
  the schedule, which under Homebrew is
  `/opt/homebrew/Caskroom/kiln/<version>/kiln`. Upgrading deletes that
  directory. The job stayed loaded, `launchctl list` still showed it, and
  nothing ran again — no log line, no status, no non-zero exit to alert on.

  A box exists so nobody has to remember to check, so one that stops quietly
  is worse than no box: the operator believes commits are being gated when
  they are not. It happened to a real box here the moment 0.3.4 landed.

  The schedule now names the stable path the package manager repoints —
  `/opt/homebrew/bin/kiln` — and only when it resolves to the same binary
  that is running, so a box installed from a local build is never quietly
  scheduled against a different kiln.

  `kiln box status` also reports a schedule whose binary has gone, since that
  is the check which would have caught this without anyone going to look.

## [0.3.4] - 2026-08-23

### Fixed

- **kiln reported "gate failed" when warden said it could not run the gate.**
  Every non-zero exit from warden became `ErrGateFailed`, so a missing
  toolchain was posted as a red `Kiln / Prove — gate failed` on a commit
  nothing had looked at. Observed on a real box, on a healthy `main`.

  Warden's exit codes are a sysexits(3) contract: `1` is a rejection, `75`
  (`EX_TEMPFAIL`) is contention, `78` (`EX_CONFIG`) is a step whose toolchain
  is not installed. kiln now reads them, and reports the last two as
  `ErrToolMissing` and `ErrGateUnavailable` — with exit code 3, not 2, since
  claiming a change was rejected is a claim nothing there is entitled to make.

  The check stays a *failure* conclusion, deliberately. A commit whose gate
  never ran has not been gated, and a neutral conclusion posts as a success
  commit status, which would show an unverified commit green. What changes is
  the claim, not the colour: the title is now "gate could not run".

  Anything unrecognised is still a gate failure, which is the safe direction —
  an exit code kiln has not been taught about must not excuse a commit.

### Changed

- **The internals are layered.** `internal/` is now
  `domain`, `application`, `infrastructure` and `interfaces`, with `boot` as
  the composition root. `internal/arch` walks every non-test file and fails
  the build if an import points the wrong way, so the layering is checked
  rather than merely intended.

  Nothing users can see changed, and no behaviour with it. It is listed here
  because every internal import path moved: a branch opened before this will
  conflict across most files, and rebasing it is mostly a matter of
  `internal/x` becoming `internal/<layer>/x`.

## [0.3.3] - 2026-08-23

### Fixed

- **A box that lost its token replayed every merged pull request.** The
  tokenless fallback recognised a merged pull request by asking whether its
  head was an ancestor of the watched branch. That only holds for a merge
  commit: a squash or rebase merge writes a new commit, so the head is never an
  ancestor and every merged pull request read as unmerged.

  Found on a real box within the hour. dispatch squash-merges. With a token it
  skipped 42 pull refs and built none; the moment the token went away it
  started gating #31, which had merged. The token went away because
  `brew upgrade` moved the binary to a new path and the keychain ACL still
  trusted the old one — a box has no way to answer the approval dialog that
  follows, so it silently degrades to no token.

  The baseline now records every pull ref a repository already had, not just
  the ones a token said were open, and a tick that could not ask GitHub falls
  back to it. With a token nothing changes: the API is still the authority, and
  a pull request open at install time is still gated on every tick. Without
  one, a box gates a pull request as soon as anybody pushes to it — the head
  moves, so the baseline stops covering it — which is the most a box that
  cannot post a commit status could usefully do anyway.

## [0.3.2] - 2026-08-23

0.3.0 and 0.3.1 were tagged but never published, and no artifacts exist for
either. Both release builds died on a doctor test that read the runner's
environment instead of describing its own: `release.yml` grants
`id-token: write` so cosign can sign keylessly, which means an OIDC identity is
present there and nowhere else the test had ever run. The test asserts the
warning doctor gives a box with *no* identity, so it passed locally, in CI and
on `main`, and failed only once a tag was pushed — the one moment the mistake
is expensive. Fixed in #33; the environment gap that hid it is #34.

Both tags are left where they are. Quietly re-pointing a public ref to tidy up
is worse than explaining it.

### Added

- **`KILN_COSIGN_KEY` — keyed cosign signing.** Kiln passed it to cosign's
  `--key` for the signature and the provenance attestation alike, so both
  claims about an artifact are made by the same signer. Any form cosign
  accepts: a key file, `env://VAR`, `k8s://ns/name`, or a KMS URI. Empty keeps
  keyless, unchanged.

  This is what makes a self-hosted builder work. Keyless needs an ambient OIDC
  identity to prove; with none, cosign falls back to the browser device flow —
  which is a hang, not an error. A real tag failed this way after 22 minutes,
  publishing one of six images before the device code expired, and the tag had
  to be repaired by hand.

- **`kiln doctor` reports the signing mode**, and warns for the two
  configurations that hang rather than fail: keyless with no OIDC identity in
  the environment, and a key file with `COSIGN_PASSWORD` unset. Both are
  invisible until a release is already half-published, which is why doctor is
  the place to say it.

### Fixed

- **`kiln doctor` failed every tag-only pipeline.** It planned each artifact
  against whatever ref is checked out — a branch, normally — even for an
  artifact declared `on: [tag]`, which can never be built from one. For the
  common `tags: [sha, semver]` that produced "no moving tag ... publish semver
  only on tag events", advising the operator to do exactly what the config
  already said. On senat-os that was six failures and a non-zero exit on a
  correct pipeline, which is worse than no check: the one signal before a
  release was entirely noise, and it was the run that should have reported the
  signing problem. A tag-only artifact is now planned against a tag, labelled
  as hypothetical when doctor is not standing on one. A branch build that
  really has no moving tag still fails, and a test pins that.

- **A fresh box republished every release the repository had ever cut.**
  Nothing bounded tag discovery to tags that appeared *since* the box was
  installed, and a new box has an empty ledger, so every tag on the remote
  looked like new work. A tag is a publishing event, so this did not merely
  re-gate history — it pushed images and wrote fresh provenance for versions
  that were signed long ago. senat-os has 133 tags.

  A box now records the tags a repository already had on its first tick and
  builds only what happens after. The record lives in `.kiln/baseline.json`,
  beside the run ledger rather than inside it: seeding the ledger with
  synthetic successes would have made `kiln box runs` list runs that never
  happened, and the ledger is the evidence trail. A tag later moved to a
  different commit is built again, because the artefact it would publish is
  not the one that was recorded.

  Only tags are baselined. The branch tip and any open pull requests are
  current work, and building them is both the point of installing a box and
  the only sign the operator gets that the pipeline runs at all. A box that
  already has run history is not given a baseline, since it has built its tags
  already and a baseline written underneath it could silence a tag that is
  mid-backoff after a real failure.

  Together with the closed pull request fix, a first tick on senat-os goes
  from 523 jobs to 3.

- **A box gated every pull request the repository had ever had.** Discovery
  fetches `+refs/pull/*/head` and built every ref it found. GitHub never
  deletes those refs, so they are not the open pull requests — they are the
  complete history of them. Measured on the repositories here: vorhut had 99
  such refs against 3 open pull requests, senat-os 390 against 2.

  The first tick of a new box therefore re-gated hundreds of long-merged
  commits at minutes apiece — on senat-os, about two days of work — and posted
  a commit status on each one. Discovery now builds a pull ref only while its
  pull request is still open, and says how many it skipped and why. Where
  there is no token to ask with, a head already contained in the watched
  branch has certainly been merged and is skipped on that evidence alone;
  anything still unaccounted for is built, and still fails closed as a fork.

  It shipped because every test created a pull ref and expected a job back,
  which is exactly what an open pull request looks like. Nothing had ever
  described the closed one. Found by installing a box on a real repository and
  reading its first tick: it announced it was building `refs/pull/4/head`,
  which had merged some time ago.

### Changed

- **`docs/operating.md` said GitHub deletes `refs/pull/N/head` when a pull
  request closes.** It does not, and that belief is what produced the bug
  above. The tick description now says what actually happens, and a new
  section describes what a box installed on an existing repository does *not*
  do with that repository's history.

## [0.2.1] - 2026-08-23

### Fixed

- **`kiln login` panicked before it reached the API.** `WhoAmI` built a
  `Client` literal instead of calling `NewClient`, leaving `HTTP` nil and
  `BaseURL` empty, so the first request dereferenced a nil pointer. That is
  step two of the three-command quick start, and it failed on every path —
  interactive and `--with-token` alike. A box could not be set up at all
  without writing the keychain by hand.

  It shipped because `WhoAmI` had no test: every other call site goes through
  the constructor that sets those fields, so nothing exercised the one place
  that did not.

  Note for whoever installs a box: **log in with the same binary the box will
  run.** The keychain item names the permitted reader with `-T`, so a token
  stored by a different build makes every unattended tick block on an invisible
  permission dialog.

## [0.2.0] - 2026-08-22

Putting kiln in front of a real fleet, and fixing what that exposed.

### Added

- **`args:` on `kind: image` — one Dockerfile, several images.** A repository
  routinely builds more than one image from a single Dockerfile, differing only
  by a build argument. Kiln had no way to express that, which meant it could
  not build the repository this was found in: senat-os produces six images, and
  `senat-api`, `senat-runtime` and `senat-voiceprobe` are one Dockerfile
  differing only by `BIN=`.

  A map rather than a list, so an argument given twice is an error YAML catches
  for free. No passthrough form (`--build-arg FOO` taking FOO from the
  environment) on purpose: a build whose output depends on the box's
  environment is not reproducible from the commit, and that reproducibility is
  the whole claim kiln makes about an artifact.

  The arguments are recorded in the provenance, at
  `buildDefinition.externalParameters.buildArgs` — two images from one commit
  and one Dockerfile would otherwise carry identical attestations while their
  contents differ, and whoever reproduces the build needs them. Flags render
  sorted, so the same inputs produce the same command line and the same
  statement.

  On a `kind: binaries` entry `args` is a load error; goreleaser owns that build.

## [0.1.3] - 2026-08-20

Both entries came from installing a box on a real repository and watching what
it did.

### Fixed

- **`kiln box install --every 10m` ignored the flag.** Go's flag package stops
  parsing at the first non-flag argument, so anything written after the verb —
  the natural way to write it — was silently dropped and the default applied.
  The verb is now separated before parsing, so both orders work.

### Added

- **`kiln box install --branches-only`** runs `poll` rather than `watch`: the
  tracked branch, no pull requests, no tags, and no GitHub token needed for
  any of it. Pointing a fresh box at a repository with a dozen open pull
  requests otherwise means gating all of them before it reaches the branch you
  care about, which on a laptop is an afternoon of fans.

### Changed

- **The docs say to give the box its own clone.** Kiln is careful with a shared
  checkout — a detached worktree per phase, a lock between ticks — but it
  cannot keep other people out, and a working copy is where branches get
  checked out and reset. A tick that overlaps one of those gates a commit
  nobody is looking at any more.

## [0.1.2] - 2026-08-19

Two things a box needs before it can be left alone: a pipeline you did not have
to write, and a failure that does not spin.

### Added

- **`kiln init`** writes `.kiln.yaml` from what is already in the repository: a
  Dockerfile becomes an image artifact with the registry path derived from the
  git remote, a `.goreleaser.yaml` becomes a binary release, and a repository
  with neither gets a pipeline that proves and publishes nothing rather than an
  invented artifact. It says what it inferred, refuses to overwrite without
  `--force`, and names a missing `.warden.yaml` out loud — kiln runs no checks
  of its own, so a pipeline without one proves nothing.

  The generated file is parsed by kiln's own loader before it is written. A
  generator that emits something its loader rejects is worse than no generator.

### Fixed

- **A failing commit is no longer re-gated on every tick.** CI runs once per
  push; a watch loop runs every few minutes forever, and nothing in kiln
  distinguished the two. The first real box produced **222 runs, 205 of them
  failures** in an afternoon — re-running `go test -race` across thirteen open
  pull requests every five minutes on a laptop, none of which was ever going
  to pass without somebody pushing a fix.

  A failed commit now waits before its next attempt: fifteen minutes, doubling
  to an hour and staying there. Not "never again", because a failure is often
  not about the commit — a registry down, a dependency yanked, a tool missing
  from the box — and those get fixed without anybody pushing anything. A
  genuine breakage settles into an hourly heartbeat instead of a spin.

## [0.1.1] - 2026-08-19

Everything in this release came from trying to move one real private repository
off GitHub Actions, and most of it from the attempt failing.

### Added

- **`kiln login` and `kiln box install` — two commands between installing kiln
  and having a build box.** The honest instructions used to be a cron line
  with a token in it, or a Kubernetes manifest plus a container image carrying
  your whole toolchain. Both are places people stop, and neither is necessary:
  a box is a machine that already has your tools on it, usually the one you
  are typing on.

  `kiln login` stores the token in the macOS keychain or the freedesktop
  secret service, falling back to a 0600 file and saying so rather than
  pretending. It validates the token before storing it, so a wrong one is
  caught at the moment it is pasted rather than on a scheduled tick nobody is
  reading. `kiln box install` writes a launchd agent or a systemd user timer,
  loads it, and ticks immediately.

  Two traps the installer handles, both found by installing it: a launchd
  agent inherits `/usr/bin:/bin:/usr/sbin:/sbin` and nothing else — the first
  box found thirteen commits and failed all thirteen on a missing `warden` —
  so the unit carries the PATH you installed with; and a background job
  reading the keychain pops a dialog unless the binary is on the item's access
  list, which `kiln login` arranges.

### Fixed

- **Kiln can post results outside GitHub Actions at all.** The Checks API
  refuses anything that is not a GitHub App —
  `403 You must authenticate via a GitHub App` — and inside Actions this is
  invisible, because the `GITHUB_TOKEN` there *is* an app installation token.
  The first time kiln ran against a repository from a box, every check silently
  failed to post, which made the whole "require the Kiln checks in branch
  protection" story impossible with a personal access token.

  Kiln now falls back to commit statuses on that specific 403, once per
  process. Branch protection accepts either as a required context, so the name
  still gates a merge; the body is plainer. `kiln doctor` no longer promises
  check runs it may not be able to create.

### Added

- **`tasks:` — the automation a pipeline needs that is neither a check nor an
  artifact.** Named commands routed by event (`pull_request`, `push`, `tag`,
  `schedule`), each posting its own `Kiln / <task>` check so branch protection
  can require one and a red check names the thing that broke.

  The line this does not cross: **a task cannot mint provenance.** The signed
  artifacts of a run are exactly what `publish:` produced, so growing this
  surface can never dilute the claim kiln exists to make. `.warden.yaml`
  remains the only check language; this is automation, and it is deliberately
  the weakest of the three things a pipeline does.

  Tasks run after publish, in a disposable worktree pinned to the commit —
  never the operator's working copy — with the environment scrubbed on an
  untrusted head, exactly as the gate runs. One failure does not stop the
  others: artifacts are a set, tasks are independent errands, and hiding the
  second problem behind the first helps nobody. `allow_failure` records a
  failure without failing the run, and concludes the check *neutral* rather
  than red, because a red check for something declared advisory is how a wall
  of red gets ignored.

- **`services:` — containers the gate needs beside it.** The blocker the first
  migration found: skene and vorhut both use Actions service containers, so
  neither could leave. An image, an environment and a readiness probe; the gate
  and every task get `KILN_SERVICE_<NAME>_HOST/PORT`.

  The host port is allocated by docker and read back rather than fixed. A box
  runs many repositories, and two pipelines both binding 5432 would collide in
  a way that reads as a flaky test. Loopback only, since a test database should
  not be reachable from the network. Readiness is polled before the gate
  starts, because a gate that begins before postgres accepts connections fails
  in a way nobody debugs twice. Teardown is guaranteed — after the tasks, on
  failure, on cancellation, and a service that fails to start takes down the
  ones already up before returning.

  **`keep:` on a task** copies declared globs out of the worktree before it is
  destroyed, into `.kiln/runs/<run-id>/<task>/` — the local answer to 22
  upload-artifact uses. Kept on failure too, especially on failure: the log
  that explains a failure is exactly what somebody wants after the tree is
  gone. A glob matching nothing is reported rather than passed over. Patterns
  cannot escape the worktree, including through a symlink, because the pattern
  comes from the repository and retention writes somewhere an operator reads.
  Bounded at the last 20 runs.

  **`pull_request:` on a task** commits what the command changed, pushes the
  branch and opens or updates a pull request — the capability 19 repos depend
  on the shared nox-remediate workflow for. Nothing happens when the worktree
  is clean: an empty commit and a pull request saying "nothing to fix" is how
  an automation becomes noise. One branch, so a daily task updates its own
  pull request rather than opening thirty; labels applied on creation only, so
  an operator who removed one is not fighting the machine every morning; the
  branch rebuilt from the commit under test, so yesterday's fix does not
  outlive the code it was fixing. A failed task proposes nothing. A task routed
  to `pull_request` may not open one — that is a loop with a write credential
  in it — and an untrusted head is refused again at runtime.

  Scheduled tasks fire from the watch tick, against the head of the tracked
  ref, with the last run recorded beside the ledger so an interval survives a
  restart. A box that was off for a week fires each due task **once** when it
  comes back — cron catch-up is how a nightly remediation job opens seven pull
  requests at breakfast. A task is marked fired *before* it runs, so one that
  takes the process down does not re-fire on every restart.

  Commands run under `sh -euc`: `-e` so a script that fails halfway fails
  rather than reporting the status of its last echo, `-u` so a typo'd variable
  is an error instead of an empty string deleting the wrong directory.

- **`kiln verify --policy` — verification you can adopt without adopting
  kiln.** Producing provenance means changing how you build; checking it does
  not. The policy file declares whose signature counts, which builders are
  acceptable and whose source verdict is required, so the rules live in a
  reviewable file in the consumer's repository rather than in whatever flags
  somebody typed into a pipeline step. A flag that contradicts the policy is a
  usage error, and a misspelled field is a load error rather than a rule that
  quietly checks nothing.

  `provenance.builders` is what makes it general: a GitHub Actions workflow
  identity is as valid a builder as kiln's own, so an artifact kiln never
  touched verifies with the same command and the same report.

- **The source verdict is verified from the artifact, against the gate's own
  key.** With `source.keys`, kiln checks warden's DSSE envelope with ed25519
  directly — cosign fetches it, cosign does not judge it, because
  `verify-attestation` would check the signature of whoever *attached* the
  summary rather than the gate that made it. No clone of the repository and no
  `warden` binary on the verifying machine. Every configured key is tried
  rather than the one the envelope names: a DSSE `keyid` is
  attacker-controlled metadata, useful for picking a key out of a roster and
  worthless as an authorisation.

- **`kiln doctor` checks registry credentials before a build, not after.**
  `image:` has always accepted any registry — Docker Hub, ECR, Harbor, one on
  your own box — but the push is the last thing a publish does, so a missing
  `docker login` surfaced only after the gate had run and the image had been
  built, and repeated every tick on an unattended box. Doctor now reads
  docker's own configuration and says so up front.

  Docker Hub in particular: docker records it as `https://index.docker.io/v1/`
  and always has, so a check looking up "docker.io" would report a missing
  login that is right there. A credential store or helper counts as present —
  holding credentials outside that file is its entire job — and an
  unreadable or absent config is reported as *unknown* rather than missing,
  because a CI runner may inject credentials in a way this cannot see.

- **`kiln verify --json`** emits the report for a job that has to act on which
  link broke. The exit code is unchanged and the message goes to stderr, so
  stdout stays parseable.

### Fixed

- **A `go install`ed kiln knows what it is.** Installing from the module path
  passes no ldflags, so the binary reported `kiln dev (unknown) built unknown`
  — leaving the operator of a provenance tool unable to say which provenance
  tool they were running. The module version and VCS stamp the toolchain
  already embeds are read when the link-time values are absent. A release's
  own ldflags still win.

## [0.1.0] - 2026-08-18

First release. Kiln takes a commit warden has already gated, builds it, signs
what comes out, and attaches enough evidence that nobody downstream has to
trust the machine it ran on.

### Added

- **Prove.** `kiln run --sha S --event E` runs warden's gate on a pinned,
  disposable worktree — never the operator's working copy, because an
  uncommitted edit sitting in a checkout would otherwise end up inside a signed
  image. A commit carrying a note signed by a key the operator pinned in
  `KILN_TRUSTED_KEYS` may skip the re-prove; without pinned keys there is no
  skip, since `warden verify` with no `--key` would validate a note signed by
  anyone, including the pull request author.

- **Publish, as a typed list.** `publish:` takes artifacts of `kind: image`
  (docker build, push, `cosign sign`) and `kind: binaries` (delegated to
  GoReleaser). Kiln reads `.goreleaser.yaml` before building and **refuses a
  release config with no `signs:` block**, so a verifiable release does not
  depend on whether somebody remembered.

- **A provenance chain with two authorities.** Kiln attaches SLSA v1 build
  provenance signed with its own cosign identity, and carries warden's signed
  Verification Summary Attestation **without re-signing it**. A summary
  re-signed by the builder would attest to the builder; carried intact, the
  source verdict stands on warden's key alone. Kiln refuses an unsigned
  summary, a `FAILED` verdict, and one whose commit is not the commit it built.

- **`kiln verify <ref>`** walks a published artifact's whole chain — signature,
  provenance, builder identity, source gate — and reports which links are
  established rather than a single yes.

- **Isolation as a function of the event.** Fork pull requests never inherit a
  skip and never publish. The caller states intent; the policy decides.

- **Unattended operation.** `kiln watch --every D`, or `--repos /srv/*` for a
  fleet from one process. An `flock` per repository so overlapping cron ticks
  serialise instead of racing, a phase timeout so a hung `docker pull` cannot
  pin a watcher, a reaper for the worktrees killed runs leave behind, and a
  local docker prune bounded to the images this pipeline publishes — never a
  registry, because a deleted digest is a rollback RollOps can no longer
  perform.

- **Four surfaces over one engine.** CLI, MCP (read-only by default; push and
  tag runs refused unless `KILN_MCP_ALLOW_RUN=1`), optional `kilnd` HTTP with
  bearer auth and HMAC webhooks, and GitHub Checks as the human UI. There is no
  deploy tool on any of them, and adding one would be a category error.

- **Exit codes cron can act on:** `2` the gate rejected the change, `3`
  configuration or toolchain, `75` another kiln holds the repository. "Your
  code is wrong" and "this machine is broken" are different pages.

### Notes

Kiln is deliberately not an Actions clone, not a `runs-on` worker and not CD.
Where it loses to the alternatives, and to whom, is written down in
[`docs/competitive.md`](docs/competitive.md) rather than left for an operator
to discover.

[Unreleased]: https://github.com/klarlabs-studio/kiln/compare/v0.17.1...HEAD
[0.17.1]: https://github.com/klarlabs-studio/kiln/compare/v0.17.0...v0.17.1
[0.17.0]: https://github.com/klarlabs-studio/kiln/compare/v0.16.0...v0.17.0
[0.16.0]: https://github.com/klarlabs-studio/kiln/compare/v0.15.1...v0.16.0
[0.15.1]: https://github.com/klarlabs-studio/kiln/compare/v0.15.0...v0.15.1
[0.15.0]: https://github.com/klarlabs-studio/kiln/compare/v0.14.3...v0.15.0
[0.14.3]: https://github.com/klarlabs-studio/kiln/compare/v0.14.2...v0.14.3
[0.14.2]: https://github.com/klarlabs-studio/kiln/compare/v0.14.1...v0.14.2
[0.14.1]: https://github.com/klarlabs-studio/kiln/compare/v0.14.0...v0.14.1
[0.14.0]: https://github.com/klarlabs-studio/kiln/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/klarlabs-studio/kiln/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/klarlabs-studio/kiln/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/klarlabs-studio/kiln/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/klarlabs-studio/kiln/compare/v0.9.2...v0.10.0
[0.9.2]: https://github.com/klarlabs-studio/kiln/compare/v0.9.1...v0.9.2
[0.9.1]: https://github.com/klarlabs-studio/kiln/compare/v0.9.0...v0.9.1
[0.9.0]: https://github.com/klarlabs-studio/kiln/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/klarlabs-studio/kiln/compare/v0.7.1...v0.8.0
[0.7.1]: https://github.com/klarlabs-studio/kiln/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/klarlabs-studio/kiln/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/klarlabs-studio/kiln/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/klarlabs-studio/kiln/compare/v0.4.1...v0.5.0
[0.1.3]: https://github.com/klarlabs-studio/kiln/releases/tag/v0.1.3
[0.1.2]: https://github.com/klarlabs-studio/kiln/releases/tag/v0.1.2
[0.1.1]: https://github.com/klarlabs-studio/kiln/releases/tag/v0.1.1
[0.1.0]: https://github.com/klarlabs-studio/kiln/releases/tag/v0.1.0

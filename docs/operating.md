# Operating Kiln

## The box

Kiln runs other programs. A machine that runs Kiln needs, on `PATH`:

- `git` — always
- `warden` — always
- `docker` — if an `image` artifact publishes
- `goreleaser` — if a `binaries` artifact publishes
- `cosign` — if anything publishes at all
- `nox` — only with `prove.nox: true`

It also needs a checkout of the repository and credentials for the registry
(`docker login`) and the forge (`GITHUB_TOKEN`).

Check all of it at once:

```bash
kiln doctor
```

`doctor` runs no gate, builds nothing and pushes nothing, so it is safe on a
busy box at any time. It reports `ok`, `warn` and `FAIL`; only `FAIL` exits
non-zero (3).

A `warn` is usually a deliberate choice — no token on a laptop, no trusted keys
on a box that always re-proves. Read them once and then ignore the ones you
meant.

## Unattended

The daemon-less default is cron:

```cron
*/5 * * * *  cd /srv/glossa && /usr/local/bin/kiln watch --once >> /var/log/kiln.log 2>&1
```

Or a process, if you would rather supervise one:

```bash
kiln watch --every 5m
```

One process can watch a fleet, which beats N cron entries when the boxes share
a docker daemon:

```bash
kiln watch --every 5m --repos '/srv/*'
kiln watch --once --repos /srv/api,/srv/worker
```

Each repository needs its remote's URL in `KILN_REMOTE_URLS`
(`/srv/api=https://github.com/acme/api.git;/srv/worker=https://github.com/acme/worker.git`).
Trusted decisions (whether a commit is the branch's tip, which tags exist,
which commit a pull request is) ask that URL and never the clone's
configuration, which untrusted runs can write (#220). One URL cannot be every
repository's, so a fleet ignores `KILN_REMOTE_URL` and `GITHUB_REPOSITORY`. A
repository without an entry fails its ticks and refuses push and tag claims.

Repositories tick in sequence. The expensive parts of a tick already saturate
a build box, so running four concurrently makes all four slower and the output
unreadable. One repository failing does not stop the others — that is the
whole reason to run a fleet from one process rather than accept a single point
of failure.

`--every` runs its first tick immediately — an operator starting a watcher
wants to know now whether it works, not in five minutes.

### What a tick does

0. Reap abandoned worktrees, prune docker, then refuse the whole tick if the
   disk has less than `KILN_MIN_FREE_GB` free (exit 69; see *Disk*)
1. Ask GitHub which pull requests are open, and which of those are same-repo
   (once per tick; the answer is reused below). Without a token, or if the API
   fails, nothing is known to be closed and every pull request is a fork
2. `git fetch` the tracked branch (fatal if it fails)
3. Fetch pull request heads (not fatal):
   - with GitHub's answer, only the open ones —
     `+refs/pull/<n>/head:refs/kiln/pr/<n>` for each, batched into as few
     `git fetch` calls as fit on a command line — then delete any
     `refs/kiln/pr/*` whose pull request is no longer open, so the local
     namespace does not grow with the repository's history. If that fetch
     fails, the wildcard below is used instead
   - without it, `+refs/pull/*/head:refs/kiln/pr/*` — every pull request ever
     opened, as before (a non-GitHub remote simply has none)
4. `git fetch +refs/tags/*` (not fatal)
5. Drop any pull ref whose pull request is no longer open
6. Drop any tag the box inherited (see *What a new box does not do*)
7. Drop any version tag a newer release on the same major line has overtaken
   (see *Old tags are not rebuilt*)
8. Drop any job whose SHA **and** ref already have a *succeeded* run
9. Hold back any job that starts a container — an image to build, a service
   beside the gate — while the docker daemon is not answering
10. Execute the rest, one job at a time, each once it has a build slot. A
    pull request job asks the remote for its head again when it gets the
    slot, and is not built if the head moved on; while it runs it asks every
    minute, and a head that moved cancels the run and frees the slot. Such a
    run is recorded as `superseded` and is no failure of the commit; the new
    head is built on the next tick (#245)

A pull request opened between step 1 and step 3 is picked up on the next tick.

Only a success marks a commit as built. A failure is retried, but how soon
depends on whose failure it was:

- **The box's** — a missing toolchain, a held lock, a timeout, a registry or
  network error, or anything kiln cannot place — backs off 15m, 30m, then
  hourly, so a fixed box recovers without anybody pushing. After 6 such
  failures in a row it is retried once a day: a box broken for hours is
  fixed by a person, who can then run it again at once with
  [`kiln retry`](#run-a-commit-again-now-kiln-retry).
- **The commit's** — the gate rejected it or a task exited non-zero — is
  retried as soon as kiln, a tool version or the pipeline changes, and
  otherwise once a day. Re-running it unchanged would only repeat the verdict.
  Push a fix, or change what it depends on, to retry it sooner.
- **The gate's own load** is 3 inconclusive runs in a row in which the gate's
  own processes used most of the machine's CPU. It waits for the commit or its
  inputs to change, and otherwise is retried once a day. See
  [the gate oversubscribes the machine by itself](#inconclusive-the-gate-oversubscribes-the-machine-by-itself).

A task that does not apply to the commit — an old pull request that predates
the script the task runs, see [`tasks`](configuration.md#tasks) — is not a run
failure: the ledger records the task as `not_applicable` and the run succeeds,
so the commit is not retried for a file it can never grow. Its check still
concludes `failure`, titled "not applicable", because a skipped check would
satisfy branch protection for a commit nothing checked.

One failing job does not stop the others — otherwise anybody who can open a
pull request could halt the pipeline.

### Run a commit again now: `kiln retry`

When you have fixed what failed (a full disk, a broken tool, a flaky test),
ask the box to run the commit again at its next tick instead of waiting for
its retry:

```sh
kiln retry --box NAME --sha <full commit id> --reason "the disk was full"
```

- **What it asks.** One commit of the box's repository, by its full id, run
  once **on a ref where its latest run failed**. It retries a failure and
  nothing else. The box builds one commit as several jobs when it sits on
  several refs, such as a release tag on main's head. The request goes to the
  job whose latest run on its own ref failed: if main succeeded and the tag
  failed at publish, only the tag runs, and main publishes nothing more. If
  more than one ref failed, the first in the box's job order takes it (the
  tracked branch, then tags, then pull requests); to retry another failed ref
  of the same commit now, run `kiln retry` again for the same commit: each
  request takes one failed ref. If no ref of the commit failed, nothing runs,
  nothing is published twice, and the request is used up ("the commit has no
  failed run to retry on any ref this box builds it as" in the box log). A
  run deferred for want of a slot keeps its request for the next tick. If the failed run had published
  some artifacts before failing, the requested run publishes them all again
  from the first, as the scheduled retry would. The run is recorded with the trigger `requested`, the request's id,
  your reason, its time and the uid that owns the request file.
- **What it does not skip.** It skips only the wait for a retry. The run goes
  through the queue, the machine's load, the head check and every guard, and
  the gate runs whatever proof exists: no provenance skip, no tree or
  merge-result reuse, no republish. A commit the box does not build as a head
  right now (a fork whose head is not approved, a closed pull request, any
  other commit) is not built for it; the request waits until it expires.
- **Used once, for 7 days.** The box records each request it acted on, and
  ignores requests older than 7 days.
- **Only from you.** The request goes into a directory only you can write,
  and the box reads it but never creates or widens it. It trusts a request
  only when the directory and every directory above it are root's or yours and
  writable by no one else, and the file, opened without following a link, is
  a regular file with one link, yours, writable by no one else, and at most
  4 KiB ([ADR 0018](adr/0018-an-operator-retry-request.md)).
  - A box on its own user (`kiln box install --user`) reads
    `/Library/Kiln/retry` (`/var/lib/kiln/retry` on Linux), which its install
    made yours. A box on its own user installed before `kiln retry` reads no
    requests: install it again.
  - A box that runs as you reads `kiln/retry` in your configuration
    directory, which `kiln retry` makes.
- **No agent can ask.** There is no MCP tool for it.

**This only fully holds once the box runs as its own user.** On a box that
still runs as you, a gate runs as you too, so it could write a request as
well, or delete the box's record of the requests it acted on. What it would
gain is an earlier retry of a commit whose latest run failed, which the box
would retry anyway, through every check, and nothing else: no run of a
commit that succeeded, no skipped gate, no fork approval, no other commit, no
credential. The reason it gives is shown as one line with every control
character replaced, and only in `kiln status --json`. `kiln retry` says so when it writes a request for such a box.

### What a new box does not do

A box installed on an existing repository does not gate or publish that
repository's history. Two things would otherwise make it try.

**`refs/pull/N/head` outlives the pull request.** GitHub never deletes these
refs, so what a fetch returns is not the open pull requests — it is every pull
request the repository has ever had. senat-os has 390 of them against 2 open.
A pull ref is therefore built only while the API says its pull request is
open. Where there is no token to ask with, a head already contained in the
watched branch has certainly been merged and is skipped on that evidence
alone; anything still unaccounted for is built, and still treated as a fork.
A box with a token fetches only the open heads, but its first tick still
records every pull ref on the remote (via `git ls-remote`) in the baseline, so
losing the token later does not bring the closed ones back.

**Tags do not go stale.** `v2.1.0` is as valid a tag today as the day it was
pushed, so there is no state to filter on — only the fact that it predates the
box. The first tick records the tags already present in `.kiln/baseline.json`
and builds what happens after. This matters more than it sounds: a tag is a
publishing event, so without it a new box would push images and write fresh
provenance for versions signed long ago.

A tag later moved to a different commit is built again, because the artefact
it would publish is not the one that was recorded — unless a newer release has
overtaken it (see below). A box that already has run
history is not given a baseline — it has built its tags already, and one
written underneath it could silence a tag that is mid-backoff after a real
failure.

The branch tip and any open pull requests are *not* baselined. They are
current work, and building them is both the point of installing a box and the
only sign you get that the pipeline runs at all.

### Old tags are not rebuilt

The baseline only helps a box that starts with an empty ledger. A box that is
already running has no such watermark, and a failing tag is never silenced by
a success — the backoff only spaces its retries out. One box here retried
`v0.0.0`, `v0.1.0` and `v0.2.0` about seventy times each, long after newer
releases had shipped.

So a version tag is built only while it is current **within its own major
line** (`v0.*`, `v1.*`, `v2.*`, …):

- it is **newer than the newest release of that line that shipped** — a tag
  with a succeeded run in the ledger, or one the baseline recorded; or
- it is **the newest version tag of that line**.

Everything else has been overtaken and is skipped, with a `skipped superseded
tags` log line giving the count. Some consequences:

- Each major line is judged on its own. `v1.9.5` cut after `v2.0.0` shipped is
  usually a security backport, so it is built; `v1.9.4` behind a shipped
  `v1.9.5` is not. The incident tags all share major 0, so a newer `v0.x`
  overtakes them.
- A box that has shipped nothing yet builds the head of each release line, not
  its whole history.
- A release cut since the last success is built even while its build keeps
  failing, and that failure does not bring the older tags back.
- Versions are ordered by semver precedence, so `v1.0.0-rc.1` is overtaken by
  `v1.0.0`, and `v1.1.0-rc.1` is ahead of it.
- A tag that is not a version (`v`-prefix optional, `MAJOR.MINOR.PATCH`,
  optional pre-release and build metadata) — `nightly`, `release-2026-10` — has
  no place in the order and is built exactly as before.

A repository that does need an overtaken tag built — an older patch re-cut on
the same line, say — opts out, and every tag is built as before:

```yaml
watch:
  superseded_tags: true
```

### A release that stopped halfway

A tag's run publishes its images one after another. One that stops at the
fourth of five leaves three published, the fourth perhaps pushed but not
signed, and the fifth not built. Before a tag's run builds anything, it reads
from the registry what an earlier run of the tag published, image by image:

- **Not there.** The image's version tag (or its `sha-` tag, for an image
  without one) doesn't exist. The image is built, signed and attested as
  always.
- **Complete.** Every tag of the release but `latest` names one digest. That
  digest's signature and its provenance attestation verify with the box's
  public key, and the attestation names this repository, this tag, the
  tagged commit, this image and this tag's plan entry for it (`planEntry`, a
  digest of the image's entry in the tagged commit's `.kiln.yaml`). The
  image is left as it is and its digest is
  recorded as this release's (`reused` in the run record). Nothing is signed
  again, and `latest` is never moved back. Which kiln built it doesn't
  matter: a release run by hand with the same key counts. The builder is
  logged.
- **Half.** The tag exists, but any of the above doesn't hold. The run is
  refused before anything is built, naming the image and what it lacks.
  An image built by kiln 0.15 or earlier is always half: its provenance
  names no plan entry, so it can't prove which plan built it. So is one
  whose entry differs from the tag's plan now.

A registry the box can't read refuses the run too; it is never taken as
"not there". At the end of a run that reused images, each reused tag is read
again. If one names another digest by then, the run fails and names it.

To rebuild a half image and move its tags, the operator names it with the
exact digest the refusal named:

```sh
kiln run --event tag --ref refs/tags/v1.2.3 --sha "$(git rev-parse 'v1.2.3^{commit}')" \
  --replace-unproven ghcr.io/example/app-migrate@sha256:<the digest the refusal named>
```

The flag is typed for one run. No setting, `.kiln.yaml` or clone sets it,
and nothing a box runs by itself (`kiln watch`, the daemon, a schedule)
does. It acts only on images this run finds half, at the digest named:
- **another digest** (the tag moved since the refusal), or **an image the run
  doesn't find half**, refuses the run before anything is built;
- **a complete image** named in it is left alone.

The run record keeps the flag as typed (`replace_unproven`), and each
replaced image's entry names the digest it replaced.

**The box's public key.** A box with a repository signing key (ADR 0012)
proves with the committed `.kiln/signing/cosign.pub`, if
`KILN_SIGNING_KEY_FINGERPRINT` pins it. A box that signs with
`KILN_COSIGN_KEY` (a key file, `k8s://`, a KMS URI) needs
`KILN_COSIGN_PUBLIC_KEY`: the path of that key's public half. It is never
derived from the signing key, which would need the key file's password or
the `k8s://` secret. Keyless signing is not supported here: a keyless
signature can't be tied to the box without an identity, and kiln doesn't
guess one. Without a public key, a found version tag can't be proven, and a
retried release is refused like a half one. `kiln doctor` warns about a box
that publishes images on tags and can't prove them.

With a public key set, each new image is verified with it once after it's
signed and attested. A public key that isn't the signing key's pair fails
the first release, not the next completion.

Binaries (goreleaser) are not covered: a GitHub release that already exists
is not completed.

### Seeing what it would do

```bash
kiln watch --once --dry-run
```

Runs nothing, prints the job list. Safe even on a box with no gate installed.

### Exit codes

| Code | Meaning |
|---|---|
| 0 | fine |
| 2 | the gate rejected the change, or a job failed |
| 3 | configuration or toolchain — a broken machine |
| 64 | usage |
| 69 | the box cannot build right now — too little free disk |
| 75 | another kiln holds this repository, or the machine did not admit the build within the wait: every build slot stayed taken, or the load stayed high (`kiln run`) |

2 and 3 are separated on purpose: 2 needs a developer to fix their code, 3
needs an operator to fix a machine. Alert on 3 and 69.

A task that is not applicable to the commit does not count towards 2: nobody
can fix an old commit by adding a script to it.

## Concurrency

Kiln takes an exclusive `flock` per repository at `.kiln/lock`. It is advisory,
held on an open descriptor, and released by the kernel when the process exits
— including a SIGKILL — so a crashed build never leaves a repository wedged.

| Caller | Busy repository |
|---|---|
| `kiln run` | refuses, exit 75, naming the holder |
| `kiln watch` / `poll` | skips, exit 0 — overlap is expected under cron |
| `kilnd` | waits, bounded by the build timeout |
| `--dry-run`, `status`, `doctor`, `verify` | never takes the lock |

`--every` locks per tick, not for the loop's lifetime, so a long-lived watcher
does not shut out an operator's `kiln run` between ticks.

If you need to know who holds it: `cat .kiln/lock`.

### Build slots: one machine, many repositories

The repository lock says nothing about the machine. A Mac running eight box
agents on the same half-hour schedule started eight `go test -race` runs and
docker builds in the same minute, went 11.8 GB into swap, and failed builds
with "no space left on device" — failures recorded against innocent commits.

So builds also take a **machine build slot**. `KILN_MAX_PARALLEL` (default
`1`) is how many exist; `0` removes the limit. A slot is a `flock` on one of
`<user cache dir>/kiln/slots/0..N-1` (`~/Library/Caches/kiln/slots` on macOS,
`~/.cache/kiln/slots` on Linux; `KILN_SLOT_DIR` moves it), so like the
repository lock it is released by the kernel when a build dies however it
dies. A slot is held around the build only — fetching and discovery are free.

**A pull request whose own note stands in for its gate takes no slot
([#398](https://github.com/klarlabs-studio/kiln/issues/398)).** Before it
asks for one, a box (and `kiln run`) checks a same-repository pull request
exactly as its run would: the box's note for the commit verifies as signed by
a trusted key, the box still holds that same note afterwards, and the remote
holds it too. If it does, and `prove` is the only step routed for
`pull_request` (no task, no service), the run is recorded and its check
posted as a skip, in about ten seconds, while every slot may be held by a
long build. Anything else, including a note that changed or went away during
those checks, or an operator's retry request, records nothing and posts
nothing, and the run asks for a slot as before and decides again; the gate
never runs without one. A tree-keyed or equivalent proof still takes a slot.
Pushes and tags always do: their skip still builds and publishes. These runs
hold the repository lock like any other, so on one box they run one at a time.

Boxes that run as their own users ([ADR 0017](adr/0017-a-user-per-box.md))
still take the machine's slots in turn, from one directory: the migration
script makes `/Library/Kiln/slots` (`/var/lib/kiln/slots` on Linux), root's,
group `_kiln`, mode 3770 (sticky), with a root-owned `queue` directory (3770)
and root-owned `.seq` and `.turn` files in it, made afresh on every install
(anything a box left under those names goes to a root-only `.kiln-aside`
directory beside it, and the script says so), adds the box user and you to
`_kiln`, and names it in the box's unit as `KILN_SLOT_DIR` (unless the unit
already names one). Until your other boxes move too, reinstall each with
`KILN_SLOT_DIR=/Library/Kiln/slots` exported, after logging in again so you
are in `_kiln`; the script warns while they don't.

Every member of `_kiln` can write that directory, so every name in it is
treated as planted by someone else (review of #284). kiln opens each one
without following a link, uses it only when it is a regular file with one
link, and writes, truncates, dates or changes the mode of it only through
that descriptor and only when it is its own uid's or root's. The directory
is sticky, so no box can unlink or rename another's entries. A group-writable
slot directory that is not sticky is refused.

What one box can still do to another through it changes **order and timing,
never integrity**: no box can make another's kiln write, truncate or change
the mode of any file but its own entries, or read anything but what those
entries say. A box can:

- hold slots or keep places it took itself, which delays the others' builds;
- plant its own files under names the others read: a place with a hash it
  computed (it knows the salt, as every member does) or a `due` date it
  chose, which moves it in line, or take a slot's name first;
- squat a name another box would use next, a slot or a place, as a link, a
  FIFO or a directory: kiln refuses that entry and the other box waits for
  another slot or is refused its place, which costs availability only.

What the group can read there: a slot's holder says `pid`, a start time
and `a box of uid N`; a place in the line says the same and the commit id it
waits for. The place's name holds hashes of the repository and ref, keyed
with a per-machine salt (`.salt`, root's, mode 0640, group `_kiln`) the
install script makes afresh from `/dev/urandom` on every install, so a user
outside the group cannot confirm a repository name they guess. Every member
of `_kiln` reads the salt, so **the salt hides names from non-members only**:
another box can still confirm a repository it guesses (#288). kiln refuses a
shared line whose salt is missing, not root's, readable by every user, a
link, hard-linked elsewhere, or short. A new salt renames every place, so
reinstalling a box sweeps the line's reservations once. No repository path, command or pull request number is written
in a shared slot directory. A box's own slot directory keeps the full
holder record, which only that user can read.

Builds waiting to start wait **in line**, across every repository and process
of the user: one file per place in `<slot dir>/queue`, numbered by a counter
kept there (not the clock, so a clock stepped back cannot let a newcomer in
ahead). Only the build at the head of the line takes a slot; a build that joins
later, or happens to look the moment a slot frees, does not start ahead of one
that has waited.

The line is ordered by priority first, then by place:

- **The default branch and release tags go ahead of pull requests.** Every
  pull request is measured against the default branch, and tags ship.
- **A pull request head that keeps failing goes behind fresh pull requests.**
  From its second run that failed for the box's reasons (its environment,
  an oversubscribed machine, or the proof's publication; not the commit's
  own failures, which the retry policy settles, nor a superseded run) the
  same head asks for a place behind every
  pull request that has not failed, on any box (#203). It still builds when
  nothing fresher waits, so a blocked commit is never dropped; the box log
  says `waiting behind fresh work` with the count at debug level. The
  default branch and tags are never demoted. A head that already holds a
  place keeps its arrival number but takes its new priority the next time
  it asks for the place, which is the next tick.
- **A place belongs to a revision of a ref, not to the process waiting in it.**
  A build whose wait runs out, a job a tick defers without waiting, or a box
  stopped or killed while it waits keeps its place as a *reservation*. The
  next time that ref asks, it takes the same place again instead of joining at
  the back. A reservation only says where its ref stands: nobody waits
  behind it, except the box that just built (see *Boxes take turns*). A
  reservation nobody comes back for is dropped after 24 hours.
- **Only the current head of a ref is built.** A newer revision of a ref takes
  over the older one's place. If the older one is still waiting, for example
  in a second checkout of the same repository, it leaves the line unbuilt.
  Nothing is recorded for it (`skip ... superseded` in the tick's output).
  "Newer" is the ref's history, never the order processes asked in:
  - The same revision asking again, from another checkout or another tick,
    supersedes nothing.
  - A revision older than the one in line yields to it at once. This covers a
    box that fetched before a push, or `kiln run --sha` of an older commit.
  - A box's tick is authoritative about the ref it just fetched. If nobody is
    waiting in the ref's place, and it is only a reservation, the fetched head
    takes it even when it is older. That way a pull request rewound with
    `reset --hard HEAD~1` and force-pushed is built at once instead of after
    the reservation's 24 hours.
  - A box's tick settles a force-push in favour of the head it just fetched,
    unless the revision in line is one its checkout has never fetched.
  - A run asked for by hand never displaces an unrelated revision.
  - A tick that only reserves, because the machine was already full, never
    displaces a build waiting in line. That build starts.
- **Boxes take turns.** When one of a repository's builds starts, that
  repository becomes the box that just built. Until another repository's
  build starts, its next build goes behind every other box's place of the
  same priority, whatever the numbers say. It also waits for another box's
  reservation while that box is due back: a box that found the machine full
  and will ask again at its next tick. A box installed by `kiln box install`
  knows its interval (`KILN_TICK_EVERY`), and its reservation says when its
  next tick is due. That time and 5 minutes of slack are waited for, never
  more than 35 minutes after the reservation was kept. A reservation from a
  box that does not know its interval is waited for 20 minutes after it was
  kept. So a box with a backlog of pull requests builds one, then lets the
  boxes that waited during it go first, even if they were between ticks when
  the slot freed (#217). The default branch still goes ahead of another box's
  pull requests, and no other build waits for a reservation. See
  [ADR 0010](adr/0010-boxes-take-turns-for-the-build-slot.md).

A tick reports each deferred job that kept its place as `queued`, with how many
places are ahead of it. A job that could not keep one is reported as `defer`.

Every operation on the line holds its lock for a directory read and a few
renames. A process stopped while holding it (`SIGSTOP`, a suspended laptop)
delays the others by at most 10 seconds: a join then fails the tick loudly. A
build that already has its slot starts anyway, and a box that gives its place
up stops waiting in it either way.

Upgrade every box sharing a slot directory together. The release before this
one names its places by bare number and does not see this release's places.
While both run, a box not yet upgraded can start ahead of the upgraded ones,
which still wait behind it. Neither removes the other's places.

| Caller | Every slot taken |
|---|---|
| `kiln watch` / `poll` | waits in line up to 15 minutes, then **defers** the job, keeping its place: exit 0, `queued` in the output, nothing written to the ledger, so the commit is neither blamed nor backed off and the next tick builds it from the same place. Remaining jobs in the tick take their places without waiting again. |
| `kiln run`, MCP `kiln_run` | waits in line up to 15 minutes, then refuses, exit 75, naming the holders or the build first in line. `kiln run --event tag` waits up to 2 hours, saying every 5 minutes that it still waits (#399). Stopped with Ctrl-C while waiting, a run exits 75 and says nothing was built. |
| `kilnd` | waits in line like `kiln run`, then refuses `POST /v1/run` with 503 and `Retry-After: 60`; a webhook build asks again every minute, keeping its place, for up to an hour, then is dropped with a log line; once admitted it has a full hour (`BackgroundTimeout`) of its own to build (a box's watch, if one serves the repository, builds the commit on its next tick) |

Every process sharing the limit must agree on `KILN_MAX_PARALLEL` and the slot
directory: a kiln with `KILN_MAX_PARALLEL=2` uses slots 0 and 1, one with `1`
only slot 0. Slots are per user — a box agent run by another account does not
count against yours unless both point `KILN_SLOT_DIR` at a shared directory.

To see who is building: `cat ~/Library/Caches/kiln/slots/*` (macOS).

A slot bounds kiln's own builds, not the machine. Anything else on it, such as
another CI runner, an agent session building a repository, or docker, still
competes with the gate. Admission and the inconclusive verdict are for that.

### Admission: waiting for the machine's load

At the head of the line and **before it takes a slot**, a `kiln watch` /
`poll` build, a `kiln run` and an MCP `kiln_run` read the machine's one-minute
load per core. At or above `KILN_ADMIT_LOAD` (default `2`; `0` turns admission
off) the build waits, keeping its place in line and holding no slot, for up to
`KILN_ADMIT_WAIT` (default `10m`; `0` defers at once). The log says so before it
waits (`waiting for the machine load to drop`, with the load, the threshold and
the bound) and again when it starts (`machine load dropped; starting`, with how
long it waited).

If the load is still high at the end, the build leaves the line and is
**deferred** exactly like a full machine: exit 0, `defer` in the output,
nothing in the ledger, the rest of the tick deferred without waiting again,
and the next tick tries again; `kiln run` exits 75. The 10-minute bound plus
the 15-minute wait for a turn keeps a tick inside the half-hour box interval.

A high load while a slot is held counts as waiting for the slot, not for the
load: the running build is most likely what loads the machine. Only a high load
with a slot free counts against `KILN_ADMIT_WAIT`, and a build deferred for it
says `machine load`. That holds for the builds further back in line too.

The waiting build holds its turn, not a slot. Before #182 it waited with the
slot in hand, and one box waiting out load from work that was not kiln's held
the machine's only slot for 2h29m while fourteen boxes waited behind it. The
line is what keeps the boxes from all starting together on the same dip in
load: only its head may start. A load kiln cannot read (a platform other than
macOS or Linux) admits the build. `kilnd` runs wait in the same line by the same
rules. A box's scheduled tasks wait in it too, after the tick's builds and
behind every build in line; a machine with no slot for them within the wait,
or one the tick already found busy, defers them to the next tick, and they
count as fired only once they start (#196).

The start threshold sits below `KILN_OVERSUBSCRIBED_LOAD` (default `3`), so a
gate that starts has headroom before its result would stop counting. Admission
decides when a gate starts; the inconclusive verdict below still covers load
that arrives after it has.

### The QoS a box's gates run at (macOS)

`kiln box install` writes `ProcessType` `Standard` into the box's launchd
unit (#212). That does not give a gate the default QoS: launchd holds the box
and everything its gate starts at utility, and a child can't raise itself out
of it (#349, measured on macOS 27). Only `Interactive` gives default, and it
also lets gates compete with the operator's own programs, so kiln doesn't
choose it for a box.

| `ProcessType` | QoS of what a gate starts |
|---|---|
| `Standard`, or none | utility; a child can't leave it |
| `Interactive` | default |
| `Background`, `Adaptive` | a background role |

With `Background`, which boxes installed before #212 still have, launchd
confines the box and everything its gate starts to the efficiency cores,
throttles its I/O and coalesces its timers: under ordinary load a plain `git`
can stall past a test's own time bound, below `KILN_OVERSUBSCRIBED_LOAD`, so
the failure counts as real. Utility is milder, but a time-bound test can
still fail on a box where it passes in a terminal. The load gate and build
slots, not the QoS, keep a box from crowding out the machine.

`kiln doctor` names the QoS each box's gates really get. For a box still at
`Background`, `kiln box install` again (with `--user` for a box of its own)
fixes it; a box at `Standard` stays at utility until its unit asks for
`Interactive`.

## Timeouts

`KILN_PHASE_TIMEOUT` (default `45m`) bounds the gate and each artifact's
publish independently. Set `0` to disable it for a genuinely enormous build.
An unparsable value falls back to the default rather than removing the bound.

A timeout exits 3, not 2: it is a machine problem, in the same bucket as a
missing toolchain.

## Running kiln as a box

A box is a machine that already has your toolchain on it. Usually the one you
are typing on.

```bash
kiln login          # a token, stored in the OS keychain
kiln box install    # a schedule that ticks this repository
```

That is the whole thing. `box install` writes a launchd agent on macOS or a
systemd user timer on Linux, loads it, and ticks immediately so you find out
now rather than in five minutes. `kiln box status` says whether it is running
and when it last ticked; `kiln box uninstall` removes it and leaves your ledger
alone.

No token in the unit file — kiln reads the one `kiln login` stored. No
container image to maintain, because the schedule runs as you, with your PATH,
using the same `warden`, `go` and `golangci-lint` you use by hand.

Running as you is also the box's weakness: every run, a fork's included, has
your uid and HOME. On a machine whose account holds cloud or cluster
credentials, give the box a user of its own; see
[A box user of its own](#a-box-user-of-its-own).

Three things the installer handles that are easy to get wrong on your own:

- **PATH.** A launchd agent inherits `/usr/bin:/bin:/usr/sbin:/sbin` and
  nothing else. The first box installed without pinning PATH found thirteen
  commits and failed all thirteen with "warden is the source gate and kiln
  cannot pass a commit without it". The unit carries the PATH you installed
  with, so a tool installed somewhere new later needs `kiln box install` again.
- **kiln's settings.** A unit starts with almost no environment, so the
  installer copies kiln's own settings from the installing shell —
  `KILN_COSIGN_KEY`, `KILN_COSIGN_SIGNING_CONFIG`/`_TRUSTED_ROOT`,
  `KILN_TRUSTED_KEYS`, the GitHub App id and key file, the limits, how the
  box shares the machine (`KILN_RERUN_RED`, `KILN_ADMIT_LOAD`/`_WAIT`,
  `KILN_OVERSUBSCRIBED_LOAD`), the statement floor
  (`KILN_STATEMENT_REQUIRE`/`_WAIT`), `KILN_BUILDKIT_IMAGE`, and
  `DOCKER_HOST` — and prints their names. A test keeps every setting kiln
  reads either copied or left out on purpose, with its reason. Without them the box
  signs keyless, which on a machine with no OIDC identity is a browser prompt
  nobody answers. Tokens and a non-empty `COSIGN_PASSWORD` are never copied:
  the unit is plain text. The docker engine is resolved once, here
  (`DOCKER_HOST`, else the current context's endpoint), and written into the
  unit as `DOCKER_HOST` and `KILN_DOCKER_ENGINE`; the box never reads a
  docker context when it starts (#262). A box installed before that record
  refuses trusted runs until it is installed again: before upgrading kiln on
  a machine with boxes, run `kiln doctor`, which names each box whose unit
  has no pin or a `DOCKER_HOST` other than the pinned one, and the reinstall
  it needs (#270). Change a setting by exporting it and installing
  again.
- **Cluster access.** A kube client with no `KUBECONFIG` reads
  `~/.kube/config` and uses its current context, which on an operator's
  machine is often production, and a pull request can add a `kubectl` call
  to a gate ([#181](https://github.com/klarlabs-studio/kiln/issues/181)). So
  the unit pins `KUBECONFIG=/dev/null`, a configuration naming no cluster,
  and kiln hands every subprocess it starts the same, whatever it inherited:
  an exported `KUBECONFIG`, `HELM_KUBE*`, `KUBERNETES_SERVICE_*` and
  Terraform's `KUBE_CONFIG_PATH(S)` are dropped. A box that needs one cluster
  — a `k8s://` signing key, a test cluster — is installed with `kiln box
  install --kubeconfig <file>`, naming a dedicated least-privilege
  kubeconfig kept outside `~/.kube`; the unit records it as
  `KILN_KUBECONFIG`, trusted runs get that file and no other, and a fork's
  run never sees it. The installer refuses anything under `~/.kube` and any
  copy or link of `~/.kube/config`. Three things follow:
  - `HELM_KUBECONTEXT` is dropped even with an opt-in, so the file's own
    `current-context` must be the cluster you mean.
  - Running `kiln box install` again without `--kubeconfig` drops the
    opt-in. Install prints a warning naming the command that keeps it.
  - An interactive `kiln` from your shell also gives cosign `/dev/null`;
    export `KILN_KUBECONFIG` there to sign with a `k8s://` key.

  `kiln doctor` flags every installed box whose unit can reach `~/.kube`, or
  whose `KUBECONFIG` was added by hand without `KILN_KUBECONFIG`. A box
  installed before #181 has no pin: run `kiln box install` again (with
  `--kubeconfig` for a signer).

  **The pin stops an accidental fallback, not a hostile pull request.** A box
  runs as you, and on macOS a fork's gate keeps your real `HOME` (there is
  no Landlock). A malicious gate can run `env -u KUBECONFIG kubectl …` or name
  `~/.kube/config` itself. It can also mint access with `aws eks
  update-kubeconfig`, `gcloud container clusters get-credentials` or `az aks
  get-credentials` from `~/.aws`, `~/.config/gcloud` or `~/.azure`. Only
  running boxes as a separate user, or keeping production credentials off
  the account that runs them, stops that. `kiln doctor` warns while
  `~/.kube/config` exists (ADR 0013).
- **Keychain prompts.** A background job reading the login keychain pops a
  dialog unless the reading binary is on the item's access list. `kiln login`
  puts it there, so the tick does not hang behind a window nobody is looking
  at.
- **The proof push.** After a passing gate, warden pushes its signed note to
  `refs/notes/warden`. Under launchd an SSH remote whose key has a passphrase
  works only while the login agent holds the key, and a box whose push fails
  reruns the whole gate to try again
  ([#193](https://github.com/klarlabs-studio/kiln/issues/193)). So
  `box install` moves a `git@github.com:` remote (the pipeline's
  `watch.remote`, `origin` by default; fetch and push URL) to HTTPS, and fails
  if git still pushes over SSH afterwards (a global `url.….insteadOf`).
  Kiln's own git reaches it with kiln's token: the one `kiln login` stored,
  `GITHUB_TOKEN`, or a GitHub App installation token. The token is given to
  those git commands only, in their own environment with a credential helper;
  it is never in kiln's process environment, so no gate step, dependency
  script or task sees it. Warden's push keeps using your own credentials; when
  it fails, kiln pushes the note warden wrote in that run itself, on top of the
  remote's notes and never forced, and confirms the remote holds it. Where
  the commit's `.warden.yaml` turns on warden's own `status:`, which warden
  posts only after pushing the note itself, kiln then asks warden to post it
  for that note, as a republish does (below, #355). `--keep-ssh` leaves an SSH remote
  alone, for a deploy key without a passphrase. `kiln doctor` dry-runs kiln's
  push with no terminal and no agent, and flags a remote only the agent gets
  through.

### Is a box worth it?

Measure before you migrate. GitHub bills Actions per job-minute, and the
question is not "how much does CI cost" but "how much of it is Linux minutes on
private repositories", because that is the only part a box replaces. Public
repositories are free and should stay where they are — the runners cost nothing
and artifact attestations are free there too.

```bash
gh api "/orgs/<org>/settings/billing/usage?year=2026&month=8" |
  jq -r '.usageItems[] | select(.product=="actions")
         | [.netAmount, .quantity, .sku, .repositoryName] | @tsv' |
  sort -rn | head
```

That gives net cost per repository per SKU. Three things to look for:

**macOS and Windows minutes.** They bill at roughly ten and two times Linux. A
bill dominated by them is not a bill a Linux box fixes.

**Concentration.** CI spend is usually a handful of repositories. Migrating the
top two is most of the saving and a fraction of the work.

**Whether the minutes are waste.** Before moving anything, check that the
repository cancels superseded runs (`concurrency` with
`cancel-in-progress`) and does not trigger on both `push` and `pull_request`
for the same commit. Moving waste onto your own hardware is still waste.

Then price the other side honestly. A box is a fixed monthly cost and a serial
one: Actions starts every job at once, a box runs them in sequence behind its
lock, so feedback gets slower even when the machine is big enough. You also own
the toolchain — every `npm ci`, database and browser your gates need has to be
on that machine, and a gate that quietly stops running is worse than the bill.

Per-workflow attribution, when you need to know which one to fix:

```bash
gh api "repos/<org>/<repo>/actions/workflows/<id>/runs?status=completed&per_page=5" \
  --jq '.workflow_runs[].id' |
while read run; do
  gh api "repos/<org>/<repo>/actions/runs/$run/jobs" \
    --jq '[.jobs[] | select(.completed_at != null)
           | ((.completed_at|fromdate) - (.started_at|fromdate))] | add'
done
```

Job durations rather than `/timing`, whose `billable` block reports zero on
some plans.

### Give the box its own clone

Point the box at a checkout nothing else touches — `/srv/repos/<name>`, or
anywhere outside the tree you work in:

```bash
git clone git@github.com:you/app /srv/repos/app
cd /srv/repos/app && kiln init && kiln box install
```

Kiln itself is careful with a shared checkout: every phase runs in a detached
worktree, and a repository lock keeps two ticks apart. What it cannot do is
keep *other people* out. A working copy is a place where branches get checked
out, merged branches get deleted and `git reset --hard origin/main` happens —
by you, by your editor, or by an agent finishing a pull request. A tick that
started before one of those and finished after it was gating a commit that is
no longer what the branch means.

Nothing is corrupted when that happens, because the tick works from its own
worktree. What you get is a confusing run: a gate against a commit nobody is
looking at any more, or a discovery pass that finds refs which moved a second
later. On a dedicated clone the only thing moving refs is the fetch kiln does
itself.

### Git LFS and other filter drivers

A checkout runs no filter driver from the clone's configuration or yours
(#238). The clone is the untrusted runs' to write, and a driver named there
would run in the next trusted run's checkout with its secrets in reach. Kiln
writes the files through a git directory of its own that reads none of that
configuration, so nothing runs whatever a driver is called.

For Git LFS that means a path stored in LFS is checked out as its pointer
file; the run's log says so, and so does `kiln doctor`. If the build needs
the objects, set `KILN_GIT_FILTERS=lfs` in the box's
environment and reinstall it. Kiln then pins the `git-lfs` on `PATH` at boot
(the tool guard watches it, and boot refuses without one) and runs it for LFS
paths, one `git-lfs filter-process` per checkout, asking the box's pinned
remote (`KILN_REMOTE_URL`). The tradeoffs:

- git-lfs gets no kiln token, so a private repository's LFS objects cannot be
  fetched yet: its checkouts fail rather than build pointers;
- the objects are fetched into the checkout's own store and thrown away with
  it, not cached in the clone's `.git/lfs`, which untrusted runs can write;
- no other driver can be allowed: kiln writes each driver's command itself,
  and it knows git-lfs's only;
- your global git settings no longer shape a checkout: `core.autocrlf`,
  `core.eol` and `~/.config/git/attributes` are not read, so only the
  commit's own `.gitattributes` decide line endings;
- a blobless or otherwise partial clone (`--filter=blob:none`) cannot be
  checked out: the private directory cannot fetch missing objects. Give the
  box a full clone.

Git that a run's tools start later in the worktree (warden's, goreleaser's)
still reads the clone's configuration; see the threat model, B2-E1.

### Somewhere other than your laptop

Same two commands on any machine you can log into — a VPS, a NAS, an old Mac
mini. What matters is that the toolchain your gate invokes is installed there,
not what the machine is.

A Kubernetes CronJob is possible and is the *hard* path: k3s runs containerd,
so there is no docker for `kind: image` builds, and you would be maintaining a
container image carrying your whole toolchain — the thing GitHub's runner image
was giving you for free. Worth it for a fleet; not worth it for a first box.

### Watching several repositories

One schedule per repository, or one that watches a directory:

```bash
kiln watch --repos /srv/repos/* --every 5m
```

Overlap is handled: a tick that finds a repository locked exits 75 and says
nothing, which is why a five-minute schedule over a twenty-minute build is
safe.

Failure is handled too, and it is the one that bites on a real box. A commit
whose gate fails waits fifteen minutes before the next attempt, then thirty,
then an hour, and stays hourly. Without that, an open pull request with a
broken test is re-gated every tick for as long as it stays open — 205 failed
runs in one afternoon, the first time this ran for real.

### What the token needs

`kiln login` prints this and links a pre-filled form, so it is here only for
reference: **Commit statuses: write**, **Contents: write** (the proof note is
a git push over HTTPS, and a task's pull request a branch push), **Pull
requests: write** for tasks, **Metadata: read**. Scope it to the repositories kiln watches, and give kiln its own token
rather than your personal one — it runs unattended and executes
repository-authored commands.

### A box user of its own

A box that runs as you gives every run you or a pull request starts your
`~/.kube`, `~/.aws`, `~/.config/gcloud`, `~/.azure`, `~/.ssh`, `gh` token and
login keychain. On macOS nothing confines a fork's gate
([#227](https://github.com/klarlabs-studio/kiln/issues/227)). The fix is a
dedicated system user per box, `_kiln-<name>`, whose home is its own and which
cannot enter yours or another box's ([ADR 0015](adr/0015-boxes-run-as-their-own-user.md),
[ADR 0017](adr/0017-a-user-per-box.md)). `--user auto` names it for you.

```bash
kiln box install --user auto --script migrate.sh   # the box's own user, _kiln-<name>; writes the steps, changes nothing
sudo /usr/bin/install -m 600 -o root -g wheel migrate.sh /var/root/kiln-migrate-<name>.sh
sudo /usr/bin/less /var/root/kiln-migrate-<name>.sh   # review every line of root's copy
sudo /bin/sh /var/root/kiln-migrate-<name>.sh         # you run the privileged part
sudo -H -u _kiln-<name> kiln doctor --dir /Users/_kiln-<name>/boxes/<name>
```

Boxes share a user only on purpose: `--user _kiln-sign --share-user`
installs a box as a user other boxes run as too, and every box of that user
must have been installed with the flag (its unit carries
`KILN_SHARED_USER=1`). Without the flag kiln refuses. Within such a group each
box's runs can write the others' clones, ledgers and guard records, and they
share one warden key and one engine (ADR 0017 amendment 1). Another name of
the same uid is refused whatever the flag.

The boxes of a group work one at a time. Every run of the user takes the
user's run lock first, before the repository lock and the fetch, and holds
it until it ends: a box's tick, `kiln run`, an agent's run, kilnd, and a
republish inside a tick. So the group's runs don't overlap: each starts after
the one before it has ended, its cleanup included. What a run leaves behind
is found through the sweep record kiln keeps for it, with the limits
[isolation.md](isolation.md) lists for a box on its own user ("Record
deletion").
- **The lock** is a file root makes when a box joins the user
  (`/Library/Application Support/kiln/locks/<user>.lock` on macOS,
  `/var/lib/kiln/locks/<user>.lock` on Linux): root's, mode 0644, in a
  directory of root's. The box user opens it read-only to lock it and can't
  delete or replace it. A kernel lock: the system drops it when its holder
  ends, however it ends. kiln refuses to run for a marked user whose lock file
  is missing, writable by anyone but root, or reached through a symlink, and
  `kiln doctor` says so.
- **A busy lock** ends a box's tick at once: it says who holds the lock, and
  the box keeps its turn. A free lock goes to whichever box asks, until a box
  has been sent away three times in a row: from then on the free lock is
  that box's, the longest-waiting first, so a box waits about three of its
  ticks and a run, plus the runs of boxes that waited longer. A turn lapses
  when its box hasn't asked again for three of its own ticks, and after an
  hour at most. Only the user's marked boxes,
  as root's units name them, hold turns.
- **Sweeps** of the user's processes happen only inside the lock. A trusted run
  sweeps from every pending record of the user, its own box's and the
  others', before anything is compared. It also sweeps without a record
  ([isolation.md](isolation.md), "Record deletion"): by default it only logs
  each process it would end (`a sweep without a record would end this
  process`, with pid, name, start and why), and what it spares as the
  engine's or a system agent's. `KILN_SWEEP_UNRECORDED=end` in the box's
  unit makes it end them, but only on a box without a docker engine: with
  one pinned, end mode keeps trusted runs out, since the engine's processes
  can't be told from a listener a run put on its socket. `kiln doctor` says
  which mode a box is in. Switch it on only once the box log has shown, over
  some days, nothing but leftovers. A sibling box's tick waiting for the
  lock is ended too, which costs it that tick.
- **Holding the lock on purpose:** any run of the group can hold the lock for
  as long as it runs, a run without secrets included. That delays the group's
  other builds, and gives no access to anything.

kiln never runs `sudo` and changes nothing itself, not even your clone.
Review and run root's copy of the script, not the one kiln wrote: that one is
yours, and anything running as you could change it in between. The box's
program must be a plain absolute path (a unit naming `+/tmp/x`, a relative
path or odd characters is refused). It
moves the box as it is installed: the command (`watch` or `poll`), interval,
`PATH` and settings come from its LaunchAgent, not from your shell.
`--every` and `--branches-only` replace them only when you give them. The
script fixes `PATH` and names every command absolutely. Root touches only
the box user's record, the box home directory itself, your home's mode and
the new unit. Inside the box home everything is done as the box user, inside
your home as you. In order, the script:

1. creates the user if missing (a hidden id below 500, no shell, no
   password, its own group). An existing box user must already be exactly
   that, and in neither `admin` nor `wheel`, or it stops;
2. creates its home, after checking every directory above it up to `/`, and
   adds you to its group so you can read its logs;
3. checks your home is your account's and yours, records its exact mode,
   then closes it (`chmod 700`);
4. **checks as the box user that none of your credential directories is
   reachable**;
5. copies the credential files the box refers to from your home (read as
   you, never through a symlink) into `/Users/<box user>/.config/kiln/<box>/`.
   It refuses one in `~/.kube`, `~/.aws`, `~/.config/gcloud`, `~/.azure`,
   `~/.ssh`, `~/.config/gh` or your keychains, or a copy of
   `~/.kube/config`: give the box a dedicated file instead;
6. copies the checkout to `/Users/<box user>/boxes/<name>` (your clone stays).
   setuid bits are dropped, a symlink under `.kiln` is refused, and the
   remote moves to HTTPS;
7. where the installed box already trusts warden keys (`KILN_TRUSTED_KEYS`),
   has warden make the box user's own signing key and pins it. It finds the
   box's warden (`KILN_WARDEN`, else `warden`) once on the box's `PATH`, as
   the box user, who reads it into a copy in the script's own temporary
   directory, which the box user can read and not write. The script hashes
   that copy and runs it (`warden key show`, in the box's checkout, with
   only `HOME` and the box's `PATH`). If warden fails, or prints anything
   but one fingerprint (16 hex digits, or `SHA256:` and 43 base64
   characters where the checkout's gate signs with an SSH key), it stops. It pins that
   fingerprint in the new unit's `KILN_TRUSTED_KEYS`, ahead of the keys the
   box already trusts, and prints it with the warden's path and SHA-256:
   check those are the warden you installed. The private key stays in the
   box user's home; the script never reads it. Remove a key from the
   installed box's unit before generating to stop the box trusting it. A
   box that trusts no warden key gets none: it never skipped a gate on a
   note, and on macOS a fork run a maintainer approved can read the box
   user's key store ([threat model](threat-model.md) B2-I2);
8. writes the LaunchDaemon without starting it;
9. **preflights**. It refuses without the GitHub App, without a Docker
   socket the box user can write (unless `--without-docker`), or without a
   kiln binary it can run. It warns about the slots and tool directories
   you can write;
10. then, last, moves the LaunchAgent's plist to `~/Library/kiln-migrated/`
    (out of launchd's reach), stops it while holding the box's lock so no
    tick is cut short, and starts the LaunchDaemon.

Any failure puts back what changed: the old unit, and your home's recorded
mode. A set-aside unit is never left in `LaunchAgents` or `LaunchDaemons`. The
script prints the commands to roll back by hand afterwards. On Linux it is
`useradd --system`, a system unit with `User=` and `ProtectHome=yes`, and
the home is `/var/lib/<box user>`. `kiln box uninstall` on a migrated box prints
the root commands that remove it.

What changes for the box:

- **Git**: the GitHub App, whose key file is installed for the box user.
  `kiln login`'s keychain token is yours and stays with you.
- **Docker**: not your Docker Desktop, which can mount your home into a
  container as you. The box user gets an engine of its own (colima, or
  Lima), started as that user, which cannot exist before the script has
  made the user. So name its socket when you generate the script:
  `--docker-host unix:///Users/_kiln-<name>/.colima/default/docker.sock`
  (a unix socket in the box user's home, or the default socket). Install
  pins it in the unit (`DOCKER_HOST` and `KILN_DOCKER_ENGINE`; without
  `--docker-host`, the unit's own `DOCKER_HOST` or the default socket, or
  none with `--without-docker`), and drops a `DOCKER_HOST` that points into
  your home. The preflight then warns instead of refusing while nothing
  answers there yet; start the engine as the box user afterwards
  (`sudo -H -u _kiln-<name> colima start …`). Trusted runs wait while it
  cannot be reached or a container on it can write what they read
  ([isolation](isolation.md), #262). Pinning another engine with `kiln box
  install`, or moving to a box user, first asks the engine the box leaves,
  with the same check a trusted run makes: while a container there can
  write the box's files, or kiln cannot look into that engine, it refuses,
  since nothing checks that engine once the unit names another. If that
  engine is gone for good (Docker Desktop removed, its VM deleted), install
  with `--left-engine-gone`, which kiln refuses while the engine still
  answers. Your own
  containers that touch nothing of the box's do not stop it. To point a box
  that has moved at
  another engine later, `kiln box repin --docker-host <socket>|none` prints
  the steps and runs none of them. First, as the box user, a listing of
  what still runs on the old engine, which must be empty: once the unit
  names another engine, nothing checks the old one. Then the root steps
  that change only those two values in the box's system unit (a drop-in and
  `daemon-reload` on Linux) and restart it once a tick in flight is done:
  the tick's lock is taken as the box user, and root only calls
  `launchctl`, never a path in the checkout. It refuses a unit whose
  checkout is not this one. The socket check is by name: it guards against
  a mistake, not against the box user, who controls its own engine. Keep `/var/run/docker.sock`
  root-controlled, never a link into a box user's home: a box pinned to
  that default socket takes it being down for no engine, so a box user who
  could replace or remove it could hide an engine that still runs a
  container (#270).
- **Tools**: `PATH` entries in your home (`~/go/bin`, `~/.cargo/bin`) are
  dropped. Install what is there system-wide. The kiln binary must be outside
  your home. `/opt/homebrew/bin` stays in its `PATH` and you can write it:
  while any box still runs as you, a fork there can replace a tool the box
  user runs. Migrate every box of the machine, or install those tools
  root-owned.
- **Logs**: the unit names no output file. kiln opens `.kiln/box.log`
  itself as the box user, refusing a symlink (`KILN_BOX_LOG`).
- **Warden**: the box user has its own warden key, pinned by the script
  (step 7) next to the keys the box trusted before, where it trusted any.
  `kiln doctor`, run as the box user, reads the keys and the warden from
  the box's unit (its system unit before any user's, saying so when both
  name the checkout) and says which pinned key is the box's own (the one
  its warden signs its gate with) and which are others', by fingerprint,
  and warns when its own is missing; it says so when it could read no unit
  and asked this shell's warden and keys, or found no keys at all. The warden that named the key ran from the box's `PATH`,
  whose directories you can still write while any box runs as you (below).
  After the last box has moved and those directories are closed (root-owned
  tools), run `sudo -H -u _kiln-<name> kiln doctor --dir …` for each box
  once more and check its keys.
- **Slots and caches** live in the box user's cache directory. Move all boxes
  of a machine together, or point `KILN_SLOT_DIR` at a directory both users
  can write while some still run as you.

`kiln box list` shows who each box runs as, and `kiln doctor` warns about a
box that still runs as you, as root or as any login account, and about a tool
directory of the box user's that another account owns while boxes still run
as you. It names boxes that share a uid, whatever the user is called, the
ones still running as you included, and reports a group that shares its user
on purpose (every unit marked) instead of warning. A system account is cleared as a box's
own user only when it is what the install script makes: not in `admin` or
`wheel` (`sudo`, `docker`, `lxd` or `disk` on Linux), a no-login shell, a
home it owns, and no other service running as it. A unit doctor cannot read
is reported as such. Run as the box user, it also probes the other homes,
`/Users/Shared` included, for anything it can reach.

Once every box has moved, this keeps a box away from **your** credentials in
your closed home and keychain, provided no box uses your Docker Desktop.
Credentials you keep outside your home (`/Users/Shared`, a world-readable
file elsewhere) are not covered; doctor's probe looks for them. Builds and signing still
share the box user, so a fork's gate can read what the box itself holds,
such as its App key and signing identity ([ADR 0015](adr/0015-boxes-run-as-their-own-user.md#adr-0012-s3)).

## Checks, and what your token can post

Kiln reports each phase and each task under a name branch protection can
require: `Kiln / Prove`, `Kiln / Publish`, `Kiln / <task>`.

**Which API carries them depends on the token.** Check runs — the rich kind,
with a body — can only be created by a **GitHub App**. Inside Actions that is
invisible, because `GITHUB_TOKEN` there is an app installation token. A
personal access token gets `403 You must authenticate via a GitHub App`, so
kiln falls back to commit statuses: same names, same gating power in branch
protection, a one-line description instead of a body.

If you want the richer output, or a credential that is not a person's, use a
GitHub App (below).

### A GitHub App instead of a token

The recommended credential for a box. Each organisation registers its own App
([ADR 0004](adr/0004-each-org-registers-its-own-github-app.md)), and kiln
registers it for you:

```bash
kiln app create --org your-org --key-file ~/.config/kiln/github-app.pem
```

This opens a page on `127.0.0.1` in your browser (`--no-browser` prints the URL
instead). The page posts kiln's App manifest to GitHub, where you confirm the
App under your organisation; leave out `--org` for your own account. The
manifest asks for exactly these permissions:

| Permission    | Access | Why                                             |
| ------------- | ------ | ----------------------------------------------- |
| Checks        | write  | `Kiln / Prove`, `Kiln / Publish`, `Kiln / <task>` as check runs |
| Commit statuses | write | the same names where a check run cannot be posted |
| Contents      | write  | the branches of remediation pull requests       |
| Pull requests | write  | opening those pull requests, and reading fork status |
| Metadata      | read   | every App has it                                |

It subscribes to no events and its webhook is inactive, because kiln polls.
The App is private, so only your organisation can install it. It is named
`kiln-<org>`; App names are unique across GitHub, so edit it on GitHub's form,
or pass `--name`, if it is taken.

GitHub redirects back to the local page with a one-time code. kiln refuses a
redirect that does not carry the random state it sent, and serves only
`127.0.0.1` under its own address. It exchanges the code for the App and
writes the private key to `--key-file`, which must not exist yet, as a 0600
file. GitHub shows that key once. kiln never prints it, and the client secret
from the same response is not kept, because kiln does not use it. If writing
the key fails, generate a new one in the App's settings. The command prints
what to set, and where to install the App:

```bash
KILN_GITHUB_APP_ID=123456
KILN_GITHUB_APP_KEY_FILE=/Users/you/.config/kiln/github-app.pem
# install: https://github.com/apps/kiln-your-org/installations/new
```

Install it on the repositories kiln watches, set both lines where the box reads
its environment, and run `kiln box install` again: the unit carries the values
it was installed with. For the App's icon, upload a PNG export of kiln's
[`assets/logo.svg`](../assets/logo.svg) in the App's settings (GitHub takes
PNG, JPG or GIF, not SVG); for example `rsvg-convert -w 512 assets/logo.svg >
logo.png`.

To register one by hand instead, give an App the permissions in the table,
install it, download its private key, and point kiln at it the same way. An
installation id is optional:

```bash
KILN_GITHUB_APP_ID=123456
KILN_GITHUB_APP_INSTALLATION_ID=7890123
KILN_GITHUB_APP_KEY_FILE=/etc/kiln/github-app.pem   # chmod 600
```

Kiln mints an installation token from the key when it needs one and renews
it before its hour is up, so a daemon or an `--every` loop never holds a dead
one. What sits on the box is a key that can mint nothing but tokens scoped to
that installation, owned by your organisation rather than by whoever ran
`kiln login`. It also does not live in a keychain, so an upgraded kiln binary
reads it exactly as the old one did. The app id and key file go together: one
without the other is refused at boot, by name. When an app is configured it
wins over `GITHUB_TOKEN` and the stored token.

Each token is minted for **the box's repository only**, with exactly the
permissions kiln uses (checks, statuses, contents and pull requests write;
metadata read), however many repositories the installation covers and
whatever else the App was granted. A build script handed `GITHUB_TOKEN`
(goreleaser is) can write to this repository and nothing else. A box that
can't name its repository mints nothing. An App created before it had all
five permissions gets a 422 from GitHub naming the missing one; grant it in
the App's settings and accept the change on the installation.

`KILN_GITHUB_APP_INSTALLATION_ID` is optional, and on a box that watches more
than one organisation, leave it out. An app has one installation per
organisation, so a fixed id is wrong for every repository outside it. Without
one, kiln asks GitHub which installation covers each repository.

When the credential cannot see the repository at all (the app is not
installed on its organisation, the installation leaves it out, or a token
lacks access), GitHub answers every call with 404. Kiln checks the repository
once, logs one `github disabled for this repository` error saying what to
grant, and posts nothing more for the rest of that tick. Pull requests are
treated as forks, as they are without a token.

#### Round trip: proving `kiln app create` against GitHub

For maintainers, before a release that changes `kiln app create` or its
manifest. The tests run the flow against a fake GitHub, so only a real run
shows two things: that GitHub accepts the manifest, including its inactive
webhook, and that the form posted from `127.0.0.1` reaches GitHub's new-App
page and comes back. It takes about 15 minutes and touches no real org or App.

1. **Build the commit under test.**
   ```bash
   git clone https://github.com/klarlabs-studio/kiln /tmp/kiln-rt && cd /tmp/kiln-rt
   git checkout <commit> && go build -o /tmp/kiln-rt/kiln ./cmd/kiln
   ```
2. **Create a throwaway org** at <https://github.com/organizations/plan>: the
   Free plan, an obviously disposable name such as `kiln-rt-<date>`, no
   repositories, no members.
3. **Run the flow.**
   ```bash
   mkdir -p /tmp/kiln-rt/keys
   /tmp/kiln-rt/kiln app create --org kiln-rt-<date> --key-file /tmp/kiln-rt/keys/app.pem
   ```
   - The browser opens `http://127.0.0.1:<port>/` and goes on to the org's
     pre-filled new-App page. If GitHub rejects the manifest instead, its
     exact error text is the result.
   - After you create the App, the browser comes back to `127.0.0.1` with a
     "registered and its key is saved" page.
   - The terminal prints `KILN_GITHUB_APP_ID`, `KILN_GITHUB_APP_KEY_FILE` and
     the install URL, and no key material.
   - `ls -l /tmp/kiln-rt/keys/app.pem` shows `-rw-------`.
4. **Check the App** at
   `https://github.com/organizations/kiln-rt-<date>/settings/apps/<slug>`.
   - **General:** the homepage is `https://github.com/klarlabs-studio/kiln`;
     the description names the org; **Webhook → Active is unchecked**; the
     App installs **only on this account**.
   - **Permissions & events:** Checks, Commit statuses, Contents and Pull
     requests are *Read and write*; Metadata is *Read-only*. Everything else,
     including organization and account permissions, has no access. No
     events are subscribed.
   - **Optional:** to show the key works, install the App on the org, then
     run `KILN_GITHUB_APP_ID=<id> KILN_GITHUB_APP_KEY_FILE=/tmp/kiln-rt/keys/app.pem
     /tmp/kiln-rt/kiln doctor --config-only`. It reports the App configured,
     with no `KILN_GITHUB_APP` error.
5. **Negative check (optional):** run step 3 again with the same
   `--key-file`. It must refuse at once ("exists; choose a new path") and
   open no browser.
6. **Clean up.** Delete the App (its settings, **Advanced → Delete GitHub
   App**), then the org (**Settings → General → Delete this organization**),
   then `rm -rf /tmp/kiln-rt`, which removes the key.

Record pass or fail for each step in the release PR. For a failure, give
GitHub's exact error or a screenshot of the settings page; never paste the key.
An active webhook, or a rejection over `hook_attributes`, is a manifest bug to
fix before the release.

## Rotating the signing key

A box signs with one key, `KILN_COSIGN_KEY`. Verifiers accept a list
([ADR 0001](adr/0001-artifact-key-rotation.md)), so a rotation is an overlap
on the verifying side, never a moment when everything switches at once:

1. **Add the new public key to every verifier** first: `signature.keys` in
   each policy (`[old.pub, new.pub]`), or `--key old.pub,new.pub` where a job
   passes flags. Nothing changes yet; every artifact is still signed by the
   old key, and still verifies.
2. **Switch the boxes.** Export the new `KILN_COSIGN_KEY` and run
   `kiln box install` again, since the unit carries the value it was installed
   with. Confirm it on the box's next artifact: `kiln verify --key new.pub`
   alone passes.
3. **Wait out the deploy window**: until nothing the old key signed is still
   being deployed or rolled back to. `kiln verify` names the key that held, so
   the last artifact verified by the old key is visible in its output and in
   `--json`.
4. **Remove the old key** from every policy. Then retire its private half.

Doing it in the other order fails good artifacts: a box on the new key before a
verifier lists it produces images that verifier refuses, and a verifier that
refuses good artifacts gets switched off. Leaving the old key listed after its
private half is retired keeps accepting anything that key signs, so step 4 is
not optional.

Gate keys rotate the same way, with `KILN_TRUSTED_KEYS` and a policy's
`source.keys`, which have always been lists.

### Red pull requests rerun only when the machine is idle: `KILN_RERUN_RED`

A pull request whose head failed on its own merits is built again with no new commit when the box's inputs change (a new kiln, a tool's version) or its daily recheck comes. Such a rerun mostly comes back red again, and it takes a build slot other work waits for.

With `KILN_RERUN_RED=idle`, a box holds that rerun until no other build waits for the machine: no other place in the machine's queue, waited in or reserved, and a build slot free. What can't be told counts as busy. Once the rerun is let through it waits for the load like any build, and may take the slot ahead of a build that joined the line during that wait.

**What is never held:**
- a new commit on the pull request, which is a new head;
- a person asking (`kiln retry`);
- a push or a tag;
- a proof that only failed to publish;
- a head that failed for the box's reasons: its rerun is its way back to green, already under the environment backoff.
- a head whose own trusted note stands in for its gate: that needs no build slot, so it runs on a busy machine too.

**A held rerun is never dropped silently:**
- every tick logs it at Info;
- the tick's summary says `wait … (red, unchanged: runs again once no other build waits for the machine)`;
- `kiln status` lists it with the command that runs it now.

Its check stays as the failed run left it.

**Idle** means kiln's own line and build slots: no other kiln build waits in the machine's queue and a slot is free. Other work on the machine doesn't count here; the load is waited for afterwards, as for any build (`KILN_ADMIT_LOAD`).

Unset, a red pull request head whose daily recheck comes runs again at once; a rerun because kiln's tools changed comes last with or without the setting (below). Any other value stops boot. Switched off, the box drops its list of held reruns at its next tick, so `kiln status` no longer names any.

### Reruns because kiln's tools changed come last, one at a time

A commit red on its own merits is built again, with no new commit, when kiln's inputs change: a new kiln, or a new version of a tool such as warden. An update does that for every such commit on every box at once, on any branch.

With no setting, such a rerun comes last:
- **An idle machine.** It waits until no other kiln build waits in the machine's queue and a build slot is free, as above; what can't be told counts as busy. The load is waited for afterwards, as for any build.
- **One at a time across the boxes.** Before it builds, it takes a turn shared by every box with the same slot directory (`tools-rerun`, beside the build slots); while another box's tools rerun holds it, it waits for the next tick.

A held tools rerun is logged at Info every tick and shown in the tick's summary; `kiln status` lists those of pull requests on a box with `KILN_RERUN_RED=idle`. A new commit, `kiln retry`, and a commit whose own trusted note stands in for its gate are never held.

### Two builds that start together

The load average shows a build's start only after some seconds, so two builds that ask within seconds of each other both see the load from before either. A build that gets its slot while another box's build took one less than a minute before gives it back and looks again once that start shows in the load. This only applies while the load is watched (`KILN_ADMIT_LOAD`) and with more than one slot; the time counts toward the load wait. **Upper limit:** a build holds back this way for one minute in all, from the first time it gives a slot back; after that it starts as soon as the load and a slot allow, however many builds start around it. Only that minute ends a hold. If the load wait (`KILN_ADMIT_WAIT`) has run out by a look within the minute, the build is deferred to the next tick, keeping its place, with the reason in the log.

### Building from statements: `KILN_STATEMENT_REQUIRE`, `KILN_STATEMENT_WAIT`

A plan with `prove: {from: statement}` builds only from a commit's
delivered statement, with no gate on the box (ADR 0022). Two settings
belong to the box, not the plan:

- **`KILN_STATEMENT_REQUIRE`**, comma-separated step names: the steps
  every statement must show executed, on top of the plan's `require`.
  Empty, the box builds nothing from statements. The plan is part of the
  commit it judges, so this is the floor a commit can't lower.
- **`KILN_STATEMENT_WAIT`**, a duration (default `24h`): how long a commit
  waits for its statement, from its first attempt, before it fails.

A statement is signed with ed25519: a `KILN_TRUSTED_KEYS` or
`KILN_RETIRED_KEYS` entry in SSH form can't vouch for one. `kiln doctor`
says which entries count.

A statement must name the box's own repository: the one its remote names,
`KILN_REMOTE_URL` or `GITHUB_REPOSITORY`, never the clone's. They are
compared by host and path:

- the host without case, the path exactly, but for a trailing `.git` or
  slash;
- scheme, user, and the ports 22 and 443 don't count, so
  `git@github.com:o/r.git` and `https://github.com/o/r` name the same
  repository;
- an `ssh://` URL is not taken apart: name the remote in the https or
  `git@host:path` form;
- in the `host:path` form the path is from the login's home, so only the
  login `git` is taken apart; any other login, or none, is not judged.

A statement that names no repository is refused. A URL kiln can't take
apart, on either side, is not judged, and the box asks again; with no
remote URL the box builds nothing from statements.

warden itself isn't needed on such a box, since no gate runs. Publishing
still asks it for the source summary: without it none is attached, and
with `KILN_WARDEN_SIGNER=ssh` the publish fails. `kiln doctor` says which.

### Proofs a retired gate key signed: `KILN_RETIRED_KEYS`

A warden signing-key rotation moves the old key to `retired_keys` in
`.warden.yaml`, with a `last_signed` bound (warden ADR 0014 §3). Once you
drop the old key from `KILN_TRUSTED_KEYS`, the tree and equivalent proof keys
(`KILN_PROOF_KEY`) refuse every proof it signed, and the box proves that work
again. That's safe, but slow.

To keep lending those proofs within their bound, pin each retired key in
`KILN_RETIRED_KEYS`, comma-separated, as
`<fingerprint>@<full commit id of its last_signed>`:

```sh
KILN_RETIRED_KEYS=SHA256:abc…@3f2c…(40 or 64 hex)
```

- **Take the values from the reviewed default branch** after the rotation
  merged: `git show origin/main:.warden.yaml`, its `retired_keys`. `warden
  key list` shortens `last_signed`, so it isn't a source for the full id.
- **It's operator-pinned like `KILN_TRUSTED_KEYS`:** never read from a pull
  request or a checkout, and only used next to at least one trusted key.
- **A malformed entry stops boot**, naming the setting and the entry. It isn't
  dropped, because a dropped entry would look like reuse that silently
  stopped.
- **Each entry reaches warden as `--retired-key`** on the tree and
  equivalent verifies, and on the commit key's provenance skip
  (`KILN_TRUSTED_KEYS` with the commit's own note) and the source summary
  (`warden attest`). warden then trusts a note, or lends a proof, the retired
  key signed only on its `last_signed` or an ancestor of it.
- **Tree and equivalent need warden v0.49.0 or later; the commit key and the
  source summary need a warden with warden#510** (the release after v0.49.0).
  kiln reads which uses the box's warden takes from its help. A warden without
  one isn't given the flag there: the box logs once that it can't use the
  setting for that use, and proves the work again as before. `kiln doctor`
  says where the retired keys are used, and warns when nothing takes them.

## Disk

A tick refuses to build on a box with less than `KILN_MIN_FREE_GB` free
(default `5`, `0` disables), after the housekeeping below has had its chance to
free some. It exits 69 with one line naming how much is left, and records
nothing. Before this, a full disk failed every job of every tick in the linker,
and each failure landed in the ledger against a commit that had done nothing
wrong.

Docker gets the same treatment per job. When the daemon does not answer —
Docker Desktop failing to start, or hanging (the probe gives up after 15s) —
jobs that build an image or start a service are deferred: printed as `defer`,
not recorded, and built on the first tick after docker comes back. Jobs that
need no container carry on.

Each watch tick reaps worktrees left by killed runs — directories under the
temp dir carrying kiln's prefix, older than 24 hours, that nobody is building
in. Nothing else collects them, and a box building all day for months otherwise
fills up quietly.

"Nobody is building in" is an `flock` a run holds on its own checkout for as
long as it lives; the kernel drops it when the process dies, however it dies.
That is what makes the reaper safe on a box running two pipelines out of two
checkouts: git can only list the worktrees of the repository it was pointed at,
so a neighbour's live tree looks exactly like abandoned leavings to it, and it
would have deleted one mid-build after a day. It is also what makes the reaper
work at all — `git worktree prune` only drops entries whose directory has gone,
so a killed run leaves one registered, and a reaper trusting that listing would
treat the very leavings it exists for as live forever.

The ledger self-caps at 500 runs.

Each tick also prunes what docker holds, which on a busy box is the larger
number by some way — images are gigabytes and build cache is usually several
times that again. `docker system df` will tell you the split on yours.

**Local only.** A deleted local image is a re-pull away because the registry
holds the durable copy, and that recoverability is the whole reason this can
run unattended. Kiln never deletes from a registry and offers no flag for it:
that is unrecoverable, and it would break the rollback RollOps exists to
perform. Registry retention belongs in your package settings, with a window
wider than your longest plausible rollback.

Within "local", three rules keep it narrow:

- only repositories the pipeline publishes — never `docker image prune -a`,
  which would take every unused image on a shared daemon
- only the immutable `sha-` tags kiln generates
- never the image a moving tag currently points at, even under a sha tag,
  since the same image usually carries both

```yaml
publish:
  - kind: image
    image: ghcr.io/owner/name
    keep: 10        # sha-tagged builds retained locally; 0 never prunes
```

Build cache is a property of the box rather than of a pipeline, so it is an
environment setting: `KILN_BUILD_CACHE_MAX_AGE`, default `168h`, `0` to leave
it alone. It is the one thing here kiln did not create — the daemon's cache is
shared with every other build on the machine — but it is derived, so the worst
outcome of being wrong is somebody's next build being slower.

```bash
kiln prune --dry-run          # what would go
kiln prune --keep 5           # override the pipeline
kiln prune --cache-older-than 24h
```

Retention orders newest-first and breaks ties on the tag name. That tiebreak
matters more than it looks: a reproducible image — anything `FROM scratch`, or
built with `SOURCE_DATE_EPOCH` — reports 1970 as its creation time, so a whole
repository can tie, and without a total order `--dry-run` would name one image
while the real run removed another.

### The Go build cache

Every gate is `warden run pre-push`, which for a Go repository means
`go test -race` in a fresh worktree. Box builds used to share the operator's
own cache (`~/Library/Caches/go-build` on a Mac) and grew it by ~35 GB in
twelve hours; Go only trims entries unused for five days, so nothing kept up.

Kiln now gives its builds a cache of their own, one per box. The base is
`<user cache>/kiln/go-build` (`~/Library/Caches/kiln/go-build` on a Mac,
`~/.cache/kiln/go-build` on Linux). Each box's gate, tasks and goreleaser
release (on Linux; on macOS a run with secrets has its own, see *A run with
secrets builds with its own caches*) run with `GOCACHE` pointed at `<base>/<key>`, where the key is a hash
of the clone's path, so it stays the same across restarts. A run without
secrets (a fork's gate, a same-repo pull request, a scrubbed task) gets the
sibling `<key>-untrusted` instead.

Go trusts what it finds in its cache. A gate that could write the cache a
release reads could put its own compiled code into a signed artifact, and a
cache shared between boxes would let one repository's builds feed another's
release. Trusted builds never read an untrusted cache, and no box reads
another's.

Each tick trims the box's two caches. It also trims entries left directly in
the base, from before caches were per box; they are never used again, so
they're gone within a day:

1. remove entries unused for more than 24 hours
2. if a cache is still over `KILN_GOCACHE_MAX_SIZE` (default `10GiB`, applied
   to each cache separately, so N boxes may hold up to N times that), remove the least
   recently used until under it — but never an entry touched in the last
   hour, because Go only refreshes an entry's mtime once it is an hour old, so
   a newer one may be in use by a build running right now

Then the caches of all boxes under the base, together (#367):

3. if every cache kiln claimed under the base, all boxes' trusted and
   untrusted ones, holds more than `KILN_GOCACHE_TOTAL_MAX_SIZE` (default
   `16GiB`), remove the least recently used entries across all of them
   until under it
4. while the volume has less free than `KILN_GOCACHE_MIN_FREE` (default
   `10GiB`), go on, oldest first, and stop as soon as the floor is met

Neither rule ever removes an entry touched in the last hour. When only such
entries are left and the disk is still under the floor, the tick log warns:
the space is used somewhere else. One box does this pass at a time, under a
lock in the base that no tick waits for, and at most once every ten minutes
(a stamp in the base; a stamp from the future, or one that can't be read,
doesn't stop it). Untrusted runs of the same user can write the base, so
the pass trusts nothing it finds there. The stamp and the lock are used only
when they are regular files, never through a link, and anything else is
replaced and named in the tick log. Every removal goes through the opened
cache directory, so a shard swapped for a link can't redirect it. An entry
a build touched since the scan stays, and the free space is asked of the
volume again after each removal.

The totals count only caches under one base. A box with its own
`KILN_GOCACHE` has its own base, and its caches aren't part of another
base's total. With one user per box, each user has its own base, so the cap
and the floor apply to that user's caches alone.

The tick log says what it freed (`trimmed go build cache files=… freed=…
total_cap=… free_space=…`), and `kiln doctor` shows the total across the
base's caches and the free space. Like the rest of this section, a failure
is a warning, never a failed tick.

| Setting | Effect |
|---|---|
| `KILN_GOCACHE` unset or empty | use `<user cache>/kiln/go-build` as the base |
| `KILN_GOCACHE=/abs/path` | use that directory as the base instead (must be absolute) |
| `KILN_GOCACHE=off` | manage nothing: builds inherit `GOCACHE` as before, nothing is trimmed |
| `GOCACHE` set in kiln's environment | the operator decided; kiln injects nothing and trims nothing, whatever `KILN_GOCACHE` says |
| `KILN_GOCACHE_MAX_SIZE` | cap after the idle sweep, e.g. `20GiB`, `512MiB`; `0` keeps only the idle sweep |
| `KILN_GOCACHE_TOTAL_MAX_SIZE` | cap on all caches under the base together (default `16GiB`); `0` turns it off |
| `KILN_GOCACHE_MIN_FREE` | free space below which the caches are trimmed further (default `10GiB`); `0` turns it off |

The trimmer only ever deletes from a directory kiln claimed. Boot writes a
`.kiln-go-cache` marker into the directory when it creates it (or finds it
empty); a directory that already holds anything else is refused, the box logs
a warning and runs without a kiln cache, and the trimmer is never pointed at
it. `KILN_GOCACHE` naming Go's own default cache is refused at startup. Inside
its directory the trimmer touches only Go's two-hex-digit shard directories,
never the README, `trim.txt` or the marker. The operator's own cache is never
written by a box build and never read by the trimmer — the external script that
used to trim it can go.


### A publish builds on a builder of its own

Publishing builds start without earlier build state. Each publish that builds
an image makes a BuildKit builder of its own, `kiln-publish-<pid>-<random>` on
the `docker-container` driver, builds on it, and removes it when the publish
ends, failed or cancelled:
- **Fresh:** the builder holds no build cache and no `RUN --mount=type=cache`
  contents from any earlier build, on any builder.
- **Base images:** pulled by the builder as the Dockerfile names them; pin them
  by digest to build from exactly the image you reviewed. Images in the
  engine's local store are not used.
- **goreleaser:** a release whose `.goreleaser.yaml` builds images (`dockers`,
  `dockers_v2`, `docker_manifests`, or a hook running `docker build` or
  `buildx`) gets the builder as `BUILDX_BUILDER`, set to load what it builds
  into the engine. A release that builds none gets `BUILDX_BUILDER` naming a
  builder that doesn't exist, so an image build it starts anyway fails
  instead of using the default builder.
- **No fallback:** a publish that can't make its builder fails before building.
- **Image:** the builder runs BuildKit pinned by digest: buildx's own default
  image, `DefaultBuildKitImage` in `internal/infrastructure/publish`. kiln's
  maintainers raise the pin in a release, when buildx raises its default.
  `KILN_BUILDKIT_IMAGE` names another image, with its digest
  (`name@sha256:<64 hex>`); one without a digest fails the publish before a
  builder is made. Whoever sets it raises it.
- **Not restarted:** the builder's container has restart policy `no`, so the
  engine doesn't start it again after a restart.
- **The publish lock:** a publish holds a lock while its builder lives, and a
  trusted run holds it for its start checks, so the checks never run beside a
  live builder. It is a file, `publish`, beside the build slots, shared by
  every box that shares them. A build takes it with its slot: one that finds
  it held waits in line and keeps its place, as for a busy slot, and a tick
  defers the same way. An untrusted run gives it back at once; a republish
  takes it for its start checks only.
- **Cost:** while a publish runs, no other build of the boxes sharing the
  slots starts, trusted or not, even with a slot free.
- **Killed publishes:** a publish killed before it could clean up leaves its
  builder. The next trusted run's start removes every `kiln-publish-*`
  builder, with its container and state volume, while it holds the lock; the
  next publish also removes those whose process is gone. Nothing else on the
  engine is removed.

### A run with secrets builds with its own caches

Every run with secrets or that may publish (every push and tag run, and a
scheduled task with a write token) builds with caches of its own (#339,
#340). Each phase gets a set: the gate (setup, warden, nox), the tasks, and
every build a publish starts (`goreleaser release`, `docker buildx build`).
A set is made before the phase's first command and removed when the phase
ends, failed or cancelled. The event decides, before anything runs; no
pipeline file turns it off.
- **What's fresh:** Go's module cache, Cargo's home, npm's cache, and on
  macOS Go's build cache. On Linux a run keeps the box's trusted Go build
  cache.
- **Checked on download:** each tool downloads what the build needs and checks
  it against the commit's lockfile (`go.sum` and the checksum database,
  `Cargo.lock`, `package-lock.json`'s `integrity`).
- **No fallback:** a phase that can't make its caches fails before its first
  command; it never falls back to the shared ones.
- **Killed runs:** a run killed before it could clean up (SIGKILL, power
  loss) leaves a `kiln-fresh-*` directory in the temporary directory. The
  worktree collector removes it after a day.

The cost is a cold download per phase and, on macOS, a cold compile: every
push's gate compiles from cold there, not only a release's build.

**What a release adds**, measured for kiln itself on two cores (macOS, Go
build cache fresh too). The phases run one after the other and each removes
its set when it ends, so the peak is the largest one, not their sum:

| Phase | Set at its largest | Time it adds |
|---|---|---|
| Gate: module download, vet, race test build, lint | 884 MB (159 MB modules, 708 MB build cache) | about 2.5 minutes of cold compiling |
| Publish: four targets of `kiln` and `kilnd` | 1.07 GB (156 MB modules, 915 MB build cache) | 84 seconds |

So one release needs about 1.1 GB free while it runs, and every push's gate
the gate's 0.9 GB. On Linux the Go build cache stays kiln's, so a set is the
modules only. Several boxes on one machine add theirs together while their
runs overlap.

**The tools' per-user configuration isn't read by these builds.** That covers
Go's user env file (`go env -w`, under `GOENV`), Cargo's `config.toml` and
`credentials.toml` in `CARGO_HOME`, and npm's user and global `npmrc`. A
run that took a private registry, a proxy or a token from them now fails to
fetch, and a task that publishes with a token from them (`npm publish` with
`~/.npmrc`, `cargo publish` with `credentials.toml`) fails to authenticate.
Give them through the box's environment (its unit), which passes through:

| Tool | Set it with |
|---|---|
| Go | `GOPRIVATE`, `GOPROXY`, `GONOSUMDB`, `GOAUTH` (and `GOFLAGS`, as before) |
| Cargo | `CARGO_REGISTRIES_<NAME>_INDEX`, `CARGO_REGISTRIES_<NAME>_TOKEN`, `CARGO_REGISTRY_TOKEN`; or the repository's own `.cargo/config.toml`, which is the commit's |
| npm | `npm_config_registry`, or the project's own `.npmrc` with `${VAR}` references (for example `//npm.example/:_authToken=${NPM_TOKEN}`), which npm expands from the environment |

## The ledger

`.kiln/state.json`, or `KILN_DB`. It holds the last 500 runs.

It is runtime bookkeeping, not state. Git is the desired state; deleting the
ledger costs you a duplicate build, never correctness. If it is ever corrupt,
the error says so and tells you to delete it.

A relative `KILN_DB` resolves inside the repository, not the working directory,
so a cron entry that `cd`s somewhere else does not quietly keep a second,
always-empty ledger and rebuild everything every tick.

```bash
kiln status              # the latest run
kiln status --list 10    # the last ten
kiln status <run-id>     # one run
kiln status --json       # for scripting
kiln status --box auto   # the ledger of the box watching this repository
kiln status --stats --window 24h   # time to a verified result, p50/p90, per hour (#192)
kiln status --stats --box all      # every installed box, and the machine
kiln status --stats --steps        # warden's per-step timing, p50/p90 per step (#192)
```

**Step timings (`--steps`).** With warden v0.49.0 or later, each gate records
warden's own timing of its steps and batches (`warden run --timings-json`,
warden ADR 0009). kiln asks only a warden whose argument check names the flag;
an older one records none, as before. `--steps` shows, for each step:
- p50 and p90 of its duration;
- how often it executed, didn't (cached, predicted or skipped), or was never
  reached;
- how often it failed (failed, errored, or timed out: warden ADR 0019), and
  how often warden reported a status or outcome this kiln does not know. Such
  a step is shown as unknown, never as passed, executed or skipped;
- in how many of those runs the gate failed, or reached no verdict
  (inconclusive: a held lock, a missing tool, a cancelled or timed-out run).
  That's the gate's own verdict, from warden's exit, not the run's: a gate that
  passed before a failed build or publish is counted as passed. A failing
  gate's timings are kept: they show where the time went before it failed.

It also shows the batches' share of the Warden phase. What's left over is
warden's own work between batches, and the scanner after it.

**Untrusted runs (a fork's) appear on lines of their own**, never in the main
figures. Their gate writes the document and could report any numbers.

**kiln treats the document as hostile input, from any run:**
- It's written into a directory of the run's own, outside the worktree, and
  removed after the run.
- It's opened without following a link or blocking on a FIFO, and accepted
  only as a regular file of the gate's user with one link, up to 256 KiB.
- It's dropped whole unless its schema and counts check out, and every step
  and batch, and the batches together, fit in the Warden phase that kiln timed
  itself. A status or outcome kiln doesn't know (a later warden's) is recorded
  as `unknown` for that step alone, never as the document's own word.
- A step name that isn't a plain word is recorded as `step-<n>`.

Missing or dropped timings never change a run's result; `KILN_LOG_LEVEL=debug`
shows why they were dropped.

A box records runs in its own clone (`kiln box install --dir`), so `kiln
status` in another checkout of the same repository, an agent's worktree for
example, finds none. `--box auto` reads the ledger of the one installed box
whose origin is the same GitHub repository; `--box NAME` names one
(`kiln box list`). Kiln finds boxes by their schedule files
(`~/Library/LaunchAgents/de.klarlabs.kiln.*.plist`,
`~/.config/systemd/user/de.klarlabs.kiln.*.service`), reads only their
working directory, and opens the ledger as a file: nothing of the box's
environment or credentials is read.

A run still in `proving` hours later shows as `proving (abandoned)`. `kiln run`
is a one-shot process, so a non-terminal phase means the process died.

**Peak memory.** Each gate records the peak resident memory of its largest
process (#192). `kiln status` shows it for a run, and `--stats` gives p50, p90
and max over the window. Know what the figure is before you read it:
- **It's the kernel's own figure**, from waiting for warden: the largest of
  warden and every process it waited for, at that process's peak. It's taken
  whatever the verdict, so a failing gate, or one killed for its memory
  (#332), keeps it.
- **It's not the sum of the tree.** Two 2 GiB test processes running side by
  side show as 2 GiB, not 4.
- **On Linux it has a floor: kiln's own memory.** Go starts warden in kiln's
  address space (`CLONE_VM`). When warden then execs, Linux counts that
  address space's high-water mark toward warden's peak. So a Linux figure is
  never below what kiln itself held when it started the gate, even if the
  gate used almost nothing. Measured on Linux 7.0:
  - a kiln that had touched 300 MiB saw `true` report 310 MiB;
  - a small one saw 7 MiB, against its own lifetime peak of 12 MiB.

  So the floor is kiln's memory at that moment, not kiln's lifetime peak.
  macOS has no such floor (a bare shell reports 2 MiB).
- **Containers aren't in it.** The Docker daemon runs them, not the gate, so
  a container build's memory doesn't show here.
- **Neither is prove.setup's**, nor any task's.
- **Untrusted runs (a fork's) are on a line of their own**, because a fork's
  gate chooses how much memory it uses.
- **Runs without a figure are counted**, not read as zero: runs from an older
  kiln, or from a platform that reports none.
- **It costs nothing extra:** it's one number from a call kiln already makes,
  and one field in the ledger.

## Logs

Bolt JSON on **stderr**, always. Stdout belongs to command output and, under
`kiln mcp serve`, to the JSON-RPC stream — a stray log line there takes the
session down.

```bash
KILN_LOG_LEVEL=debug kiln watch --once 2>&1 | jq .
```

### The box log

A box installed with `kiln box install` sends stdout and stderr to
`.kiln/box.log` in the repository. Neither launchd nor systemd ever rotates
that file, and one box reached 14 MB in a few months of half-hourly ticks, so
kiln rotates it itself: first thing in every `watch` or `poll` tick, under the
repository lock, a log of 5 MiB or more is copied to `box.log.1` (older
generations shift to `.2` and `.3`, the fourth is dropped) and the live file is
truncated. About 20 MiB per box at most. The tick logs `rotated the box log`
as the first line of the fresh file, and a rotation that fails is a warning,
never a failed tick.

Copy-then-truncate rather than rename because the process rotating the file is
the one writing it: launchd and systemd's `append:` open the log with
`O_APPEND` and hand that descriptor to kiln. A rename would leave the tick
writing into `box.log.1`; a truncate keeps it on `box.log`, and append mode
puts the next write at the start rather than behind a hole.

The path is derived from the repository, not read from the unit, so a box
installed by any earlier kiln is rotated as soon as the binary it names is
upgraded — no `kiln box install` needed. Only `.kiln/box.log` is rotated: a
cron line that appends to `/var/log/kiln.log` should hand that file to
`logrotate`, which needs no `copytruncate` there because cron reopens it every
tick.

```bash
tail -f .kiln/box.log | jq .         # the live tick
ls -la .kiln/box.log*                # the live file and its generations
```

## Dry runs

```bash
KILN_DRY=1 kiln run --sha HEAD --event push --ref refs/heads/main
```

Proves for real; plans the publish instead of performing it. Reports a
placeholder digest and `signed: false`, and the `Kiln / Publish` check
concludes **neutral** rather than success, so a rehearsal cannot be mistaken
for a real artifact on a pull request page.

## kilnd

Optional. Cron stays the default; run this only if you already run processes.

```bash
export KILN_TOKEN=$(openssl rand -hex 32)
export KILN_WEBHOOK_SECRET=$(openssl rand -hex 32)
export KILN_DIR=/srv/glossa
export KILN_ADDR=127.0.0.1:8088
kilnd
```

It refuses to boot without `KILN_TOKEN`. There is no anonymous mode to forget
to turn off.

| Route | Auth | Behaviour |
|---|---|---|
| `GET /healthz` | none | liveness |
| `GET /readyz` | none | 503 if `warden` is missing — alive but useless |
| `POST /v1/run` | Bearer | synchronous, one at a time (429 while a run is in progress); a failed build is 200 with `succeeded: false` |
| `GET /v1/runs/{id}` | Bearer | one run |
| `GET /v1/runs` | Bearer | the ledger |
| `POST /v1/github/webhook` | HMAC | 202, then build in the background |

```bash
curl -sS localhost:8088/v1/run \
  -H "Authorization: Bearer $KILN_TOKEN" \
  -d '{"sha":"HEAD","event":"push","ref":"refs/heads/main"}'
```

For a pull request, send `"pr": N`, or `"ref": "refs/pull/N/head"`, so kilnd
can ask GitHub whether the head is a fork. If you send neither, kilnd treats
the pull request as a fork: no secrets, no publish, no provenance skip.
`"fork": true` can only make a run stricter. If `pr` and the ref name
different pull requests, the request gets a 400.

**The token asks for a build; it does not decide what the build is.** `push`
and `tag` get the box's secrets, publish and the provenance skip, so kilnd
checks the claim against its own clone first. A `push` must name a branch
(`refs/heads/X`; no ref means the watched branch), and the commit must be
that branch's tip, either `origin/X` or the local `X`. An older commit on the
branch is refused: rebuilding it would re-sign it and move `:latest` back. A `tag` must name
`refs/tags/X`, and that tag must point at the commit. kilnd refuses a claim it
cannot check with 400, and one the clone contradicts with 403. kilnd doesn't
fetch, so fetch a commit that was just pushed before asking for it. Even so, a
leaked `KILN_TOKEN` can still publish the current tip of a branch, or a tagged
commit. Treat the token like registry write access.

Point the GitHub webhook at `/v1/github/webhook`, content type
`application/json`, with `KILN_WEBHOOK_SECRET` as the secret. Subscribe to
**Pushes** and **Pull requests**.

A signed delivery is acted on only when it is for this box's repository (the
secret may be shared across repositories). A push is acted on only when it is
to the watched branch, and only when its commit is that branch's tip in the
clone, as a `POST /v1/run` claim must be. A tag delivery must name a tag the
clone has, pointing at that commit. A replayed old delivery therefore rebuilds
nothing, and `:latest` never moves back. Pull requests come through as
before.
Anything else gets 202 with `"status": "ignored"` and the reason. A box that
can't name its own repository ignores every delivery. It is named by
`KILN_REMOTE_URL` (which `kiln box install` records) or `GITHUB_REPOSITORY`,
never by the clone's remote, which untrusted runs can rewrite (#236).

SIGTERM stops accepting connections and then waits up to 30 seconds for
in-flight builds. A build killed midway leaves a half-written registry and a
check that never concludes.

## MCP

```bash
kiln mcp serve
```

Read-only tools: `kiln_doctor`, `kiln_status` (and `box`), `kiln_runs`,
`kiln_boxes`, `kiln_box_log`, `kiln_verify`, `kiln_plan`, `kiln_attest`. Each
one that stands for a CLI command runs that command, with the same output and
exit code. `kiln_run` builds: push and tag runs are refused unless
`KILN_MCP_ALLOW_RUN=1`. Even then, the claim is checked against
the clone, as kilnd checks it: a push's commit must be the tip of the branch
it names, and a tag must name the commit.

## Inconclusive: the machine was oversubscribed

**`Kiln / Prove` fails with "gate inconclusive: the machine was
oversubscribed".** The gate failed while the machine's one-minute load average
was at or above `KILN_OVERSUBSCRIBED_LOAD` runnable processes per core
(default `3`). Kiln reads the load when the gate starts, every 10 seconds
while it runs, and when it ends, and keeps the peak.

At that load the gate's wall-clock limits fire whether or not the change is
sound: a test worker's start timeout, a deadline inside a test, a race
detector's slowdown pushing a test past its budget. armada #251 failed its
gate at load 69.8 on 10 cores (a vitest worker start timeout) and passed at
load 3. Kiln cannot tell such a failure from a real one, so it does not decide.
The check stays red, because the commit has not passed, but the run is
recorded as the box's failure and not the commit's. It is retried on the
environment backoff (15 minutes, doubling to hourly), instead of waiting a day
like a commit the gate rejected.

Only a gate *rejection* changes. A pass under load is still a pass: load makes
a sound change miss a deadline, not an unsound one pass. A gate that could not
run, or timed out, keeps its own cause.

And only a rejection the load could have caused (#304). Kiln reads the gate's
whole output as it runs, and nox's when `prove.nox` is on, each of stdout and
stderr line by line. If no line shows a wall-clock symptom (a timeout or
deadline, a process killed or signalled, a worker that stopped answering,
memory or file handles run out, a connection refused or reset, or Node's
`ETIMEDOUT`, `ECONNRESET`, `ECONNREFUSED`, `ESOCKETTIMEDOUT`, `EAI_AGAIN` or
"socket hang up"), the failure is the commit's even under load: a lint
finding, a dependency conflict or a nox finding fails the same way on a quiet
machine. Its `Kiln / Prove` check is an ordinary failure
that names the load it ran under. Before this, vorhut #410 failed npm's
`ERESOLVE` 61 times over 3.6 days, each run thrown away as inconclusive. A test
that fails an assertion only because it ran slowly, without printing a timeout,
is reported red too: re-prove it with `kiln run --ref <ref>` once the machine
is quieter.

Kiln also records the load when the gate started and the gate's own share of
the CPU, and `kiln status` shows them. Load from other work, whether there at
the start or arriving later, is retried however often it happens.

If the check keeps coming back inconclusive, something on the box is
persistently using more CPU than it has. Find it (`top -o cpu`), move it, or
lower its parallelism. Raising `KILN_OVERSUBSCRIBED_LOAD` hides the problem
without fixing it, and `0` turns the check off. If that something is the gate
itself, see the next section.

## Inconclusive: the build host failed

**`Kiln / Prove` fails with "gate inconclusive: the build host failed"**: the
gate ran and failed because the machine under it did (#298). Kiln reads the
end of the gate's output for three causes a commit's own code does not make:

- `no space left on device`: the disk is full;
- `read-only file system` reported by the container runtime (a line naming
  the docker daemon, containerd or docker): Docker Desktop's VM disk went
  read-only, usually after the host disk filled;
- `Cannot connect to the Docker daemon`: Docker is not running.

A read-only path a test hit on its own, in its sandbox or a fixture, is not
one of these, and stays the commit's failure.

The check stays red: the commit has not passed a gate. But the run counts as
the machine's failure, so the commit is retried on the box's usual backoff
(15 minutes, doubling to hourly) instead of waiting a day as a commit that
failed on its merits. Fix the machine (free disk, restart Docker) and the
next retry goes green. A tick already refuses to start on a box with less
than `KILN_MIN_FREE_GB` free (*Disk*); this covers what fills or breaks
during a gate, and Docker's own disk, which the host's free space does not
show.

A commit could print one of these lines itself. It gains only the shorter
backoff: the check stays red until its gate passes.

**`Kiln / Prove` fails with "gate inconclusive: warden was killed"** (#332):
warden itself was ended by a signal kiln didn't send, so nothing judged the
change. Usually that's the out-of-memory killer or macOS jetsam; it can also be
an operator's `kill`, or a step of the gate killing its parent. The check
names the signal ("killed by signal 9 (killed)"), and `kiln run` exits 3.
- **It counts as the box's failure, like a host failure:** the same backoff and
  the same bound below. It's never a pass and never the commit's.
- **A gate that is killed every time** is most often one that runs the machine
  out of memory. Look at the run's log and the machine's memory, not at the
  change.
- **A fork's gate can kill its own warden.** All that gains it is this red check
  and the bounded retries, the same as naming a tool that isn't installed.
- **kiln's own timeout or cancellation** is reported as that, not as a killed
  warden.
- **A step killed inside the gate** stays what warden reports for it.

The hourly retry is bounded by count. After 6 failures in a row for the box's
reasons (`EnvironmentRetryLimit`: a host failure, an oversubscribed machine,
a missing tool, a killed warden), of one commit under the same kiln, tools and pipeline, the
commit falls back to the daily retry, and the tick says "failed 6 times in a
row for the box's reasons; retrying daily". A new commit, a change to kiln or
its tools, or `kiln run --ref <ref>` gates it sooner.

The check and the run ledger name the cause ("the disk was full", "the
container runtime's disk was read-only", "the docker daemon could not be
reached"), never the line of the gate's output that showed it: output can
carry a secret, such as a registry URL with its token (#56). The line is in
the run's log. The same holds for every prove and publish check (#307): it
names the command that failed and its exit status, and what the command
printed is only in the run's log. A task's check is the exception: it shows
the task's own output, which the task's author chose to print.

## Inconclusive: the gate oversubscribes the machine by itself

**`Kiln / Prove` fails with "gate inconclusive: the gate oversubscribes the
machine by itself", and the box log says `not retrying`.** In 3 runs in a row
of the same commit, under the same kiln, tools and pipeline, the gate failed
while the load was at or above `KILN_OVERSUBSCRIBED_LOAD`. Each time the
machine was below it when the gate started, and the gate's own processes used
at least half of the machine's CPU while it ran. Kiln reads that from the CPU
time of the gate's finished process tree. The load is the gate's own, so a
retry recreates it. The watch loop holds the commit for a day instead of
retrying it every hour, and `kiln watch` prints `stop` for it each tick.
`kiln status` shows the load and the gate's share of the CPU. `kiln doctor`
lists the held-back heads. It judges them with its own environment's tool
versions, so run it the way the box runs, or a different PATH can make it list
too much or too little.

lexora's gate ran 20 times in 7 hours this way before this rule (#211):
`parallel: true` with an uncapped `go test -race ./...`, golangci-lint, nox,
`npm run check` and govulncheck took a 10-core Mac to 3.1–8.7 per core.

The check stays red: an inconclusive result is never a pass. To fix it, cap
the gate's parallelism in the repository and push:

- Go: `GOMAXPROCS=2` and `go test -p 2` (lexora#62 did this).
- A JavaScript test runner: its worker count (for example `--maxWorkers`).
- warden: `parallel: false`, so the gate's steps run one at a time.

A new commit is gated again; so is the same commit once kiln, a tool version
or the pipeline changes, and once a day in case the reading was wrong. To
retry the commit as it is now, run `kiln run --ref <ref>` on the box. That is
the owner's retry and does not consult the bound.

Load from other work is not counted, even when it arrives after the gate
started: a gate that ran beside it got only a small part of the CPU. A run
like that, or any other result in between, starts the count again. Kiln
reads the CPU of everything it ran, not only the gate. One build slot per
machine (`KILN_MAX_PARALLEL=1`) keeps that to the gate.

## Refused: a binary on PATH changed (tool guard)

A trusted run refuses to start, with "a binary a trusted run would execute
was planted or changed", while any box's tool guard record shows an entry of
a user-writable `PATH` directory that is new or different since an untrusted
run recorded it. Nothing in kiln accepts such a change by itself; only
`kiln box ack-tools` does, and only after you decide to.

**First, look; it changes nothing.** `kiln box tools-report` (`--box NAME`,
or `--all` for every box; `--json` for the same as data; the MCP tool
`kiln_tools_report`) reads the records and reports, for each:

- which run took it (its run ID) and how that run ended: succeeded, failed,
  cancelled, or inconclusive because the machine was oversubscribed or the
  build host failed;
- how far the run was observed:
  - **observed to the run's end**: the guard compared when the run ended;
  - **the run ended, but its end could not be compared**: the comparison
    failed, and the record says why;
  - **never observed to the run's end**: kiln was stopped (killed, crashed,
    restarted) before it compared, or the run is still going;
  - **a legacy record**: taken before records named their run (#179), so
    which run took it and how it ended are unknown. It still refuses. One
    that has a finish was observed to its end, and the report says its run
    is not recorded;
  - **a baseline the operator accepted**: `kiln box ack-tools` re-took a
    fork's record. No run was observed there; the report says when it was
    accepted and which run's record it replaced (through an earlier
    accepted baseline, if it replaced one), and a later change is
    "after the baseline was accepted";
  - **looks like a baseline the operator accepted**: a record from an
    acknowledgement made before acknowledgements were recorded (no run,
    and a finish equal to its start). The record does not say so itself.
- each path it refuses: whether it is new, when the kernel last saw it
  change (during the run, after its end, or unknown when no end was
  observed), the file it ran when recorded and the file it runs now, and
  whether the recorded file is still there **as recorded** (the same
  device, inode, size, mtime and ctime), **not as recorded**, **gone**, or
  **unknown** (the record does not pin the file: no inode or change time);
- apart from those, what the guard lets through: vendor updates it accepts
  (ADR 0014) and relinks (ADR 0007).

The report says what changed and when, never who changed it. A change time
after the run's end means another process wrote the path later, which can be
your `brew upgrade`, a self-updater, or something the run left behind. The
report cannot tell those apart, and neither can a signature.

**The evidence is kept.** `ack-tools` replaces a fork's record with a new
baseline and removes any other, and before it does, it keeps the record as
it was, byte for byte, in `acknowledged/` beside the records
(`<record>-<time>.json`, mode 0600). If it cannot keep it, it replaces
nothing and the refusal stands. Each record keeps its newest 20 copies.
`kiln box tools-report --acknowledged` (`--box NAME`, `--all`, `--json`;
MCP `kiln_tools_report` with `acknowledged`) lists them: which box clone's,
which run took each, how it ended, and when it was replaced. The archive is
evidence only: nothing that decides a refusal reads it (#314).

It sits where the box user can write, like the records themselves, so a
gate could rewrite it. If you may treat the box as compromised, copy the
evidence somewhere the box user cannot write before you decide:

```sh
kiln box tools-report --all --json > toolguard-report.json
cp -Rp ~/Library/Caches/kiln/toolguard <somewhere the box user cannot write>
```

**Then decide, path by path:**

- **You can account for every refused path yourself** (you ran the upgrade
  or the install that wrote it, at that time): acknowledge with
  `kiln box ack-tools --box NAME`, or `--all` after an upgrade every box
  sees. It names every path it accepts.
- **You cannot account for one:** do not acknowledge. Treat the box as
  compromised. Stop it, and rotate the credentials it holds (its GitHub
  token or App key, registry credentials, its signing identity). Recover
  through a clean signing runner: build and sign what has to ship on a
  runner that never ran this box's untrusted gates, such as another
  machine, or a fresh box user whose `PATH` has no user-writable
  directories. Keep the saved records and report with the incident. They
  are the guard's only evidence; kiln keeps no copy of a binary.

A box whose `PATH` has no directory its user can write (as
`kiln box install --user` captures it, ADR 0017) is never refused this way.

**How a refusal shows (#351).** A box a guard refuses keeps refusing (its
tick exits 3), and says so where people look:

- **On the commits it would have proven and that wait on it:** the watched
  branch's head, and the open pull requests' heads it admits (forks as
  `watch.forks` says), each only where the pipeline routes its event to
  prove, and only if the box's ledger shows it never built, or failed for
  the box's reasons. A head it already built, or that failed on its own
  merits, keeps its own check; so does a commit a trusted run by hand
  reruns during the refusal. A ledger that cannot be read tells nothing
  until the next tick. `Kiln / Prove` fails there with the reason in
  general terms (no local paths) and what clears it. Nothing else is
  posted: where `warden/gate` is required, GitHub already shows it as
  expected and missing.
- Each commit is told once per refusal; a box without a token records the
  refusal and tells nobody until it has one. Two ticks at once tell once:
  the telling takes the repository's lock. It all goes through GitHub's
  API, because the tools on the machine may be what changed.
- **In `kiln box list`:** under the box, since when and what clears it; a
  refusal every box shares is said once, with `kiln box ack-tools --all`.
- **In `kiln doctor`:** a refusal of the tools before the guard's own message,
  which names the files; a git or container refusal, which stops trusted
  runs rather than the boot, from the box's record.

The record lives beside the tool guard's records (`KILN_TOOLGUARD_DIR`, by
default the user's cache), keyed by the box's directory, never in the clone;
`box list` reads it where the box's unit sets `KILN_TOOLGUARD_DIR`.
It ends when the guards pass: the tools' at the next boot that runs (not a dry
run, not doctor), any guard's at the next trusted run.

Nothing is acknowledged for you. Once you have, the box builds the commits on
its next retry (`kiln retry` asks for one at once), and those runs' checks
replace the refusal's. A box that runs as its own user keeps
its record in that user's cache, which your `box list` does not read; read
`kiln box log --box NAME`.

## Provenance not published

**`Kiln / Prove` fails with "gate passed, provenance not published"** — the
gate passed and warden wrote its note, but the note did not reach the remote.
warden treats a failed notes push as degraded success: it exits 0 and does not
post its `warden/gate` status, so an earlier kiln box recorded the commit
as built and the pull request waited forever on a status nobody would post
([#79](https://github.com/klarlabs-studio/kiln/issues/79)).

Kiln now confirms the note is on the remote before a trusted run counts —
branch pushes, tags and same-repository pull requests; forks publish nothing.
When it is not, the run fails with the reason, and the next tick retries it.

**Where the commit's `.warden.yaml` sets `status.enabled`, warden pushes the
note itself, with your credentials, never kiln's token** (#204): warden posts
its status only from a run in which it pushed the note, so kiln does not push
for it. On an HTTPS remote that push needs a git credential helper for
github.com that answers with nobody present (`gh auth setup-git`, or the
osxkeychain helper with a stored token); over SSH, a key with no passphrase
and no agent. `kiln box install` warns and `kiln doctor` fails when that push
cannot get through unattended; doctor's other push check covers kiln's own
token, which warden's push never has.

**The retry publishes the proof the box already holds, without the gate
([#188](https://github.com/klarlabs-studio/kiln/issues/188)),** when all of
these hold. Otherwise the gate runs again on the usual backoff (15 minutes,
doubling to hourly):

- the run is trusted and proves only (no artifacts or tasks on that event);
- kiln, its tools and the pipeline are unchanged since the gate ran;
- the failed run recorded the object id of the note its gate wrote, and the
  box still holds exactly that note: a note rewritten since, by an older or
  newer gate, is not pushed;
- `warden verify --require-signed --key <KILN_TRUSTED_KEYS>` accepts the box's
  note for that exact commit: signed by a pinned key, full scope, not an
  external or affected-scope note;
- where the commit's `.warden.yaml` turns on warden's own `status:` (which a
  gate run posts only when it published the note itself; a config that
  `extends:` another without saying counts as posting), the box can ask
  warden to post it for the existing note: a warden with `warden status
  publish` (v0.50.0 and later), the box's pinned remote URL, and
  `KILN_TRUSTED_KEYS` (#200). Otherwise the commit goes to the gate.

Where warden posts its status, the gate run whose warden could not push its
note records that note, after the same checks as a note kiln would push (that
exact object verifies, and the box still holds it). On a box that can ask
warden for the status, that run then publishes the note itself, in the same
steps and order as a republish, described next (#355): the check of the
clone's remote, the push, the default branch's tip, the status, the forge's
answer. Its build slot stays held meanwhile, at most two minutes. On a box
that cannot ask, or whose clone's remote is not the pinned one, it pushes
nothing, and the republish decides. A status that does not land in the gate
run fails it with the note out and recorded, and exactly one republish asks
warden again before the gate does.

Before it pushes anything, kiln checks that the clone's remote is the box's
pinned repository: its fetch URL (`git remote get-url`) and every URL a push
goes to (`git remote get-url --push --all`, with git's URL rewriting
applied). Otherwise the republish is refused and the commit goes to the gate.
Once the note is confirmed on the remote, kiln reads the default branch's tip
from the pinned remote, and warden's status setting there, once. It then asks
warden for the status: `warden status publish --commit <sha> --remote <name>
--key <KILN_TRUSTED_KEYS> --trusted-anchor <tip>` (and `--retired-key` for
`KILN_RETIRED_KEYS`), so warden reads its setting from the same commit kiln
read it from, even if the default branch moves meanwhile. If kiln could not
read the tip, warden is asked without `--trusted-anchor` and reads it itself. Warden takes
the remote by name and asks git for its URL, so kiln checks its fetch and push
URLs once more right before. Warden verifies the note on the remote again, reads
whether and under which context to post from that default-branch commit
(never the commit's own config), posts, and reads the note once more (warden
ADR 0015). Warden's words are in the box's log, never in the check, with the
user information of any URL in them replaced by `REDACTED`.

Then kiln reads what the forge shows for that status, as it does after a gate
(#343), under the same context warden used: the anchored tip's, read verified,
never the commit's own, which a fork could set to another required check's
name. The result is recorded on the run; where kiln could not read the tip it
is recorded as unknown.

A status that does not land fails the run, with the `Kiln / Prove` title
`gate passed, warden's status not posted`, and the commit goes to the gate,
whose run posts it. Where warden failed but the forge shows the status as
success anyway, the check says so: warden cannot have confirmed it, and if the
note changed while warden posted and its correction failed too, that success is
stale (warden ADR 0015 §2.3). Kiln never posts warden's status itself. A
passing gate run posts it again; if the gate fails, replace it by hand.

The tool and git guards run before any of the checks that execute warden or
git, as for a gate. A refusal is recorded on the failed run
(`republish_refused`), so the next tick runs the gate on its backoff instead of
asking again. The republish takes no build slot. Its work on the remote and
the forge shares one two-minute deadline: the push, the read that confirms it
and, where warden posts its status, the post and the reads after it. It fetches the
remote's notes, adds this commit's note on top in a scratch ref
(`refs/notes/kiln-republish`) and pushes that as a fast-forward, never forced.
The box's own `refs/notes/warden` is not rewritten. It then reads the remote's
notes again and posts `Kiln / Prove` only once the remote holds the very note
the box verified. `kiln watch` prints `publish` for it, and the run is recorded
with `"republished": true`. A remote holding a different note for the commit
fails the run visibly (see below). If the box dies after the push and before
the status, the next tick finds the note already there and posts.

Every run records `timing` in the ledger: `queue` (waiting for a build slot and
the machine's load), `gate`, and `publication` (pushing or confirming the note).

A transient failure (a network blip, an SSH host-key prompt) heals on the next
retry. `Permission denied (publickey)` that comes and goes is the SSH agent: see
[Moving an existing box off SSH](#moving-an-existing-box-off-ssh). One that keeps failing with a non-fast-forward or "the remote holds a
different note for a commit this run also attested" means the box and the
remote hold two notes for the same commit — a developer's push and a box
re-prove, say. warden deliberately refuses to pick one. Reconcile in the box's
clone, keeping the remote's note for the commits both sides attested (it is the
one every other verifier already reads):

```sh
git fetch origin refs/notes/warden:refs/notes/warden-incoming
git notes --ref=warden merge warden-incoming          # a plain union first
# only if that reports a conflict:
git notes --ref=warden merge --abort
git notes --ref=warden merge -s theirs warden-incoming
git push origin refs/notes/warden
git update-ref -d refs/notes/warden-incoming
```

The next retry completes; `kiln run --ref refs/pull/N/head` does it now. A
`kiln run` in a checkout with no remote at all is not affected: there is
nowhere to publish to, and kiln logs that the note stays local.

### warden's status, counted

**After a gate that ran and passed, where the commit's `.warden.yaml` sets
`status.enabled: true`, kiln reads the commit's status from the forge and
records what it shows on the run** (#343, warden ADR 0015 §1). warden posts
`warden/gate` (or its `status.context`) from inside the gate and exits 0 when
that post fails, so a missing status otherwise shows only as a pull request
that waits.

| The forge shows | Recorded |
|---|---|
| `success` | `success` |
| nothing under the context, on a read right after the gate and again about 5 s later | `missing` |
| `pending` | `pending`: what warden posts for a partial (affected-scope) gate, on purpose. Not missing. |
| `failure` or `error` | that state |
| no answer: no forge or token, no `statuses` permission, the forge failing, or more statuses than one page with the context not among them | `unknown`, never missing |

- **It never changes the run's verdict:** the run, its `Kiln / Prove` check
  and `kiln run`'s exit stay as the gate decided. It's a count, not a failure.
- **Not looked for:** skips, reused proofs and republishes (no gate of theirs
  ran), forks (their gate posts nothing), failed gates, and a `.warden.yaml`
  that only `extends` another (kiln can't settle it, and counts no guess).
- **Shown:**
  - `kiln status` adds a `status` line;
  - `--list` marks a run whose status wasn't `success`;
  - `--json` has `gate_status`;
  - `kiln status --stats` counts them over its window, with
    `gate_status_looked` and `gate_status` in its JSON.
- **It reads the forge, not warden's output,** so it works with any warden.
  The read uses the token kiln already holds (`statuses: read`, which kiln's
  App permission `statuses: write` includes).

### Moving an existing box off SSH

A box installed before #193 keeps the remote it was cloned with. Check it,
and move it once, from its own clone:

```sh
kiln doctor                    # "proof publication" dry-runs the notes push
kiln box install               # moves git@github.com: to HTTPS
kiln doctor                    # the push now needs no agent
```

Install with the same flags and shell environment the box was installed with:
it rewrites the unit as well. To stay on SSH, give the box a key without a
passphrase (`git config core.sshCommand "ssh -i ~/.ssh/kiln-box"`, a deploy key
with write access) and install with `--keep-ssh`.

## Troubleshooting

**"required tool missing: warden ..."** — the gate is not installed. This is a
failure, not a skip: a commit whose checks did not run has not passed them.

**"branch changed mid-run; re-push"** — you are on a kiln old enough to invoke
`warden run pre-push` without `--attest-only`. That form is the git hook: it
gates and then pushes, which a detached worktree cannot do and a build box
should not. Upgrade.

**"publish: tag plan for ref ... produces no moving tag"** — `tags: [sha,
semver]` on a branch push. Add `latest`, or route `semver` only to tag events.

**Every pull request shows as a fork** — no `GITHUB_TOKEN`, or the API call
failed. Kiln cannot tell a maintainer's branch from a stranger's, and the
permissive guess would hand over credentials.

**Runs never skip the gate** — no `KILN_TRUSTED_KEYS`. Kiln only skips for a
note signed by a key the operator pinned; an unpinned verify would accept a key
the PR author just generated.

**Nothing appears in GitHub Checks** — no token, or the repository could not be
identified. `kiln doctor` says which.

**A publish fails making its builder** — the engine must run the
`docker-container` driver: `docker buildx create --driver docker-container`
has to work as the box's user, and the box must be able to pull
`moby/buildkit`. A publish never falls back to the default builder.

**A worktree was left behind** — should not happen; cleanup runs even on
cancellation. `git worktree prune` clears the bookkeeping if it does.

**"release config does not sign its artifacts"** — `.goreleaser.yaml` has no
`signs:` block, so the release would ship a checksum manifest nobody can
verify. Add a cosign `sign-blob` signer over `artifacts: checksum`; kiln's own
`.goreleaser.yaml` is a working example.

**"a binary release needs a tag"** — a `binaries` artifact ran on a branch
push. goreleaser takes the version from the tag. Leave the kind on its `on:
[tag]` default.

**cosign asks for a browser during a release** — keyless signing wants an OIDC
identity, and a self-hosted box has none. Use a key pair (`COSIGN_KEY`,
`COSIGN_PASSWORD`) on a box that is not a CI provider, or supply an OIDC token.
`KILN_DRY=1` skips signing precisely so a laptop rehearsal does not hit this.

# Isolation

Proving a commit means executing code from that commit. On a pull request from
a fork, that code was written by a stranger. Everything in this document
follows from taking that sentence seriously.

## The matrix

| Event | Fork | Secrets | Publish | Provenance skip |
|---|---|---|---|---|
| `pull_request` | yes | no | no | no |
| `pull_request` | no | no | no | yes |
| `push` / `tag` | — | yes | yes | yes |

This lives in `internal/isolation`, as a pure function of two inputs with no
I/O. It can be exhaustively tested, and it is.

## The caller states intent; the policy decides

The engine consults the policy *after* the caller has said what it wants. A
`.kiln.yaml` on a fork head that lists `publish` under `pull_request` is
overruled, not obeyed. So is an MCP agent asking for a publish, and so is an
HTTP client.

That inversion is why new surfaces are cheap: they cannot express a way around
the rules, because the rules are not applied at the edge.

## Who authors `.kiln.yaml`

The box's checkout, except for a trusted push to the watched ref
([ADR 0005](adr/0005-the-box-checkout-authors-the-pipeline.md),
[ADR 0009](adr/0009-the-watched-ref-authors-its-own-pipeline.md)). A pull
request head, a pushed side branch or a tag cannot change the rules of its own
run. A push to the watched ref (`watch.ref` on `watch.remote`, as the
checkout's file names them) whose commit is on that ref's first-parent history
as fetched follows its own commit's `.kiln.yaml`, except its `watch:` block,
which is always the checkout's: whoever can put a commit there already authors the
pipeline the checkout would hold, and nothing moves the checkout. If that
commit has no `.kiln.yaml` the checkout's governs; if its file is broken, the
run fails.

The file is read when the run starts, not when the process starts, and every
run logs which pipeline governed it (`pipeline from="commit <sha>"` or
`from="box checkout at <sha>"`, with `+dirty` when the file has uncommitted
edits). A checkout behind the watched ref is reported in the box log on
every run, and `kiln doctor` says by how many commits, whether its plan
differs from the branch tip's (naming what differs) and how to fast-forward
it (#378); kiln never moves it.

A tag is built with **its own commit's plan**, and only when that commit is
on the watched branch's first-parent history as the remote reports it when
the release starts (ADR 0009, amended 2026-12-25; #374). Anything else is no
release, refused before anything is proved or built, with the reason:

- the tagged commit is not on the branch, or came in on the side of a merge
  (merge it, and tag the merge);
- the branch was rewritten since the tag and no longer holds the commit;
- the remote cannot be asked;
- the tagged commit carries no `.kiln.yaml`, or one kiln cannot read.

There is no fallback to the checkout's plan, and the checkout's plan is not
compared: a box whose checkout was not pulled builds the tag as the tag
says. The run log names the source (`pipeline from="commit <sha>"`).

**A box pinned to its checkout** (`KILN_PIPELINE_FROM=operator`, or a file
named with `--pipeline`) builds a tag with the operator's own plan: the
operator owns the box and asked for it. Such a release says so. The run log
has a warning, `RELEASE FROM THE OPERATOR'S PLAN`, with the folder (or file)
and the checkout's commit. The run's record carries `pipeline.operator:
true` with the same folder and commit. **The risk is the operator's:** a
folder that was not pulled builds an old plan. A tag whose commit no longer
has a Dockerfile that plan names fails halfway, after the first images are
published, which is how #374 began. Pin a box only when its folder is kept
at the plan its releases need.

`KILN_PIPELINE_FROM=operator` pins every run to the checkout, and so does
naming a file with `--pipeline`, unless the box also sets
`KILN_PIPELINE_FROM=commit`, which wins. Branch protection on the watched ref
is therefore the trust boundary for the pipeline its pushes run. `KILN_PIPELINE_FROM=commit` opts a box in to
commit-authored pipelines for every run not from a fork. Even then a fork's
head never authors its pipeline. The box logs a warning at every boot and on
every run that follows a commit's file, and a commit without a readable
`.kiln.yaml` fails its run.

## Why a pull request never publishes

Not just fork pull requests — any pull request.

A pull request is a proposal. RollOps deploys from branches and tags, so an
image built from an unmerged head is an artifact that nobody should ever be
able to ship. Building one is at best a waste of a registry slot and at worst a
way to smuggle a deployable artifact past review.

## Why a fork gets nothing at all

A fork pull request's head contains attacker-authored code that Kiln is about
to execute. Two consequences:

**No secrets.** The gate runs with a scrubbed environment. `internal/execx`
drops anything matching `TOKEN`, `SECRET`, `PASSWORD`, `CREDENTIAL`, `API_KEY`,
`AUTH` and friends, plus a named list covering `GITHUB_TOKEN`, registry
credentials, cosign material and `SSH_AUTH_SOCK` (agent forwarding is a live
credential, not a value). It also drops paths to credential files
(`KUBECONFIG`, `NETRC`, `GNUPGHOME`, `AWS_SHARED_CREDENTIALS_FILE`, …: the
file is the secret) and anything ending in `_URL`, `_URI`, `_DSN` or `_PEM`,
where connection strings keep their passwords. The URLs of the pipeline's own
services are added after the scrub, so a gate still reaches its database.
Dropping `KUBECONFIG` is not enough on its own, because an unset one sends
kubectl and helm to `~/.kube/config`: every subprocess, fork or trusted, is
handed `KUBECONFIG=/dev/null` unless the box opted into one file with
`--kubeconfig`, and a fork never gets that file
([ADR 0013](adr/0013-a-box-reaches-no-cluster-unless-named.md)). That stops an
accidental fallback, not a hostile fork: without Landlock (macOS) a fork's gate
runs as the box user, so although its `HOME` is a scratch (see *Caches*), it
can unset the variable, name `~/.kube/config` by its absolute path, or mint a
kubeconfig from `~/.aws`, `~/.config/gcloud` or `~/.azure`. Only a separate
box user, or no production credentials on the account, stops that.
Ordinary variables — `PATH`, `CI` — survive; `HOME`, `TMPDIR` and the tool
caches point at a scratch of the command's own (see *Caches*),
and `KILN_ISOLATED=1` is added so a repository's own checks can tell they are
running without credentials and skip an integration test rather than fail
confusingly.

This is a denylist, deliberately. An allowlist would be tighter but would break
every build that needs a variable Kiln has never heard of, and an operator who
works around the isolation is worse off than one whose unusually-named secret
slipped through.

### Confinement on Linux

The scrub keeps credentials out of the environment; it does nothing about the
files the box user can read. On Linux, kiln also confines every command of a
run without secrets (a fork or same-repo pull request: setup, the gate, nox
and tasks) with Landlock. The confined command:

- writes only its worktree, a fresh scratch directory that becomes its `HOME`
  and `TMPDIR` (removed after the command), the untrusted Go build cache, and
  (for tasks) the worktree's own index in the clone's `.git`;
- reads the system directories (`/usr`, `/etc`, `/opt`, …), the directories on
  `PATH`, `GOROOT`, `KILN_CONFINE_READ` and the clone's `.git` (the gate: only
  its object store);
- cannot read the box user's home: `~/.aws`, `~/.docker/config.json`, an App
  key, a cosign key, kiln's token file, or another process's environment
  through `/proc`. No grant may contain the home directory, even through
  `PATH`.

**The gate (setup, warden, nox) works in a repository of its own** (#345),
not in a worktree registered in the clone. warden makes worktrees of its own,
and git registers a worktree in the repository's `.git`, which the clone's is
not to the run. The run's repository holds:
- the commit's objects, in a store whose ids git recomputed from the bytes,
  so a prune in the clone can't take them away;
- the rest of the history, through `objects/info/alternates` on the clone's
  object store, which the confinement grants read only. It is joined only
  after the checkout, which reads the verified store alone; history and
  base come from the clone's store, as in a worktree of the clone;
- HEAD detached at the commit, and the clone's branches, remote-tracking
  refs, tags and warden notes, copied as object ids, and its shallow
  boundary if it has one;
- the clone's `user.name` and `user.email` and its remote's URL without
  credentials, and no other configuration of the clone's.

Everything the run writes there is removed with it, and nothing leaves it:
no ref, object or note. The clone's `.git` is unchanged. macOS keeps the
registered worktree for now (ADR 0020 decides its path).

**On Linux, a pull request from the same repository gets kiln's check, but
no signed note and no `warden/gate`** (#350). Its gate runs in a repository
of its own, and kiln takes nothing from that repository, its note
included. Confined like a fork's, the gate cannot read the box's signing
key anyway: the note warden writes is unsigned, or signed by a key warden
makes up for the run, and no key the box trusts verifies it. With
`KILN_CONFINE=off`, or on a kernel without Landlock, nothing is confined:
warden may sign with the box's key and push its note itself, over the box
user's SSH, and post `warden/gate`; kiln still neither expects nor reads
that note. Either way kiln expects no note from it:
- `Kiln / Prove` reports the gate's verdict, and that is the whole result;
- kiln publishes no note, and a confined gate cannot, so warden posts no
  `warden/gate` status on the pull request's head. Where a ruleset
  requires `warden/gate` on pull requests, such a pull request cannot
  merge on a Linux box whose runs are confined; require `Kiln / Prove` for
  pull requests there instead;
- no proof is lent to the merge: when the pull request is merged, the push
  runs the gate again, as a trusted run whose note the box's key signs.

On macOS nothing changes: the same pull request's gate runs in a worktree of
the clone, unconfined, signs with the box's key, and its note is published
and posts `warden/gate` as before. ADR 0020 will confine it there too, with
the same consequence.

**The gate gates HEAD, so after `prove.setup` kiln checks that HEAD is still
the commit** (#350). warden is not told which commit to gate: it gates what
HEAD is. A setup that moves HEAD (a `git checkout` in an install script is
enough) would have the verdict be for another commit than the one kiln
reports. So once the setup has run, a git in the run's confinement reads
HEAD, and anything but the commit kiln checked out fails the run before
the gate. This catches accidents. It is not a defence against the pull
request's author: the author writes the gate's steps too, and can make
them pass whatever they check. The verdict on a pull request is never
proof against its author; a signed note from a trusted run is.

It does not limit the network, `connect(2)` to an existing socket (the docker
socket among them), or CPU, memory and process counts. It is not a sandbox;
it closes the operator's files.

`KILN_CONFINE=auto` (the default) confines when the kernel has Landlock and
runs unconfined otherwise, including on macOS, where the command still gets
the scratch `HOME` (see *Caches*). `required` refuses to run an
untrusted command unconfined. `off` runs it as it is, with the box user's
`HOME`. `kiln doctor` says which applies. The CI job
`Landlock` runs the confinement tests on a Linux kernel with Landlock, where a
skipped test is a failure.

### Caches: a run with secrets builds with its own (#339)

On macOS a run without secrets is not confined, and it runs as the box user.
Whatever it writes there, through its environment or by absolute path, a run
with secrets would otherwise read: the Go module cache, Cargo's registry, the
npm cache and, on macOS, the Go build cache. Go and Cargo compile what is
unpacked in their caches without checking it against `go.sum` or
`Cargo.lock` again, so a planted change there runs beside the next trusted
run's credentials and ends up in what it publishes.

**Every run with secrets, or that may publish, builds with caches of its
own** (`isolation.Policy.FreshCaches`): a push's and a tag's gate (setup,
warden, nox), their tasks, a scheduled task that holds a write token, and
every build a publish starts (#340). Each phase makes an empty set before its
first command and removes it when it ends, also when it fails or is
cancelled:
- **What's fresh:** `GOMODCACHE`, `CARGO_HOME`, the npm cache and, on macOS,
  `GOCACHE`. On Linux a trusted run keeps kiln's trusted Go build cache,
  which Landlock keeps runs without secrets from writing (ADR 0019).
- **Per-user configuration is not read:** `GOENV=off`, and npm's user and
  global `npmrc` are empty files. Settings for a private registry come from
  the box's environment ([operating.md](operating.md)).
- **Who decides:** the event, through the isolation policy, before anything
  runs. No pipeline file turns it off, and whether a pipeline routes
  anything to publish doesn't count: every push and tag run gets them.
- **No fallback:** a phase that cannot make its set fails before its first
  command, as the machine's fault, never on the box's caches.
- **Where:** a `kiln-fresh-*` directory in the system's temporary directory.
  A run killed outright (SIGKILL, power loss) leaves its set; the watch's
  collector removes sets older than a day.
- **What it costs:** each tool downloads what the build needs and checks it
  against the lockfile; on macOS each phase compiles from cold. For kiln one
  release needs about 1.1 GB free at its peak ([operating.md](operating.md),
  *What a release adds*).

**A run without secrets gets a scratch `HOME`** on macOS too, as Linux gives
a confined one: `HOME` and `TMPDIR` point at a directory of the command's own,
removed after it, and `GOPATH`, `GOMODCACHE`, `CARGO_HOME` and the npm cache
are unset, so each tool's default lands there. rustup's toolchains stay
where the box keeps them (`RUSTUP_HOME`).
Go's telemetry is off in the scratch, on Linux too: otherwise the first `go`
command in a new `HOME` starts a child in a session of its own that writes
there after `go` exits, and the scratch came back after kiln removed it.
This is hygiene, not a boundary, and nothing marks it as confinement
(`KILN_CONFINED` stays unset).

**What stays open:** on macOS both kinds of run share one user until
[ADR 0020](adr/0020-runs-without-secrets-as-their-own-user.md)'s second user
is on, so runs without secrets can still poison each other; their results are
never signed with the box's key. Do not give a macOS box that serves outside
contributions production credentials.

**No provenance skip.** The warden note on a fork head was authored on that
same untrusted head. Kiln does not even run `warden verify` for a fork — there
is no verdict it could produce that would change the answer, and not running is
one less thing a hostile head can influence.

## A fork runs only once a maintainer approves it

Isolation withholds the operator's environment from a fork's code. It does not
withhold the box's files: the gate runs as the box's user. So by default
(`watch.forks: approved`) `kiln watch` builds a fork's head only once a
maintainer has approved that exact commit in a pull request review
([ADR 0006](adr/0006-a-fork-runs-only-once-a-maintainer-approves-its-head.md)).
An approved fork still runs as a fork, with no secrets, no publish and no
provenance skip.

## Nothing a fork planted in the clone runs later

A fork's gate runs in a worktree of the box's clone, and the clone's `.git`
directory is shared and writable. Every process kiln starts, including the
git that warden and goreleaser run, gets `core.hooksPath=/dev/null` and
`core.fsmonitor=false` through `GIT_CONFIG_COUNT`. Environment configuration
outranks the repository's own `.git/config`, so a hook or fsmonitor command a
fork wrote into the clone never runs, not even in a later trusted run that has
the operator's secrets. One consequence: git hooks do not run inside kiln's
runs at all.

### A checkout reads only the commit's own objects (#241)

git does not check an object's hash when it reads it, and the clone's
`.git/objects` is writable by a run without secrets on macOS. A checkout's
private git directory therefore does not borrow the clone's objects: kiln
packs exactly the commit's objects out of the clone and lets `git
index-pack` index them, which computes every id from the bytes. A
substituted loose file, or a pack whose `.idx` points an id at another
object, comes out under another id, so the commit's own is missing and the
checkout refuses. Every git kiln starts runs with `core.commitGraph=false`
and `core.multiPackIndex=false`, so a planted commit-graph or
multi-pack-index cannot answer for a commit, and `GIT_NO_LAZY_FETCH=1`, so
a promisor remote planted in the clone's configuration is never contacted
for a missing object. kiln's own reads that a trusted decision rests on
(the governing `.kiln.yaml`, `.warden.yaml`, the history behind a
not-applicable task, the equivalent key's merge and first-parent line, the
tree key's own check that the lent proof's tree is this commit's) go
through `gitobj`, which hashes every object it is handed and refuses one
whose bytes are not its id. Tools that read the clone after
the checkout (warden's history and diff steps, goreleaser's `git describe`)
still read its objects; the disposable Lima VM removes the shared clone.

### What a run leaves running (#237)

Every command kiln starts runs in its own process group, which is killed when
the command ends. A process that calls `setsid()` or `setpgid()` leaves the
group, so that kill never reaches it, and it could rewrite the clone or plant
a tool after the guards compared.

- **macOS, box with its own user (ADR 0015):** after each run without
  secrets, and before the git and tool guards compare, kiln stops every
  process of the box user that started during the run and hangs off launchd
  rather than kiln or anything older (another box's kiln, the box user's
  docker VM). Each round stops them all (SIGSTOP), kills them, and lists
  again, until a listing shows none. A record kept from the run's start
  until then makes every trusted run sweep again first, and refuse to start
  while anything remains: a respawning job, or a kiln that died mid-run.
- **macOS, box running as the operator:** a sweep by uid would stop the
  operator's own processes, so none is made. Each such run says so, and
  `kiln doctor` names the fix: move the box to its own user.
- **Linux:** Landlock keeps a run without secrets off `.git` and `PATH`, and
  every descendant keeps that domain, so a leftover process cannot do this
  harm. A container it starts on the box's docker engine is not in that
  domain (below).

How a sweep decides, and what it cannot reach:

- **Holders.** Only kiln itself, or a process of the box user older than
  the run, holds a process. A child that an older process of another user
  forked for the box user (the running cron, sshd) is a leftover.
- **pid reuse.** Each round stops the leftovers (SIGSTOP), lists again, and
  kills only a pid that still names the same process (the same start and
  uid). Any other stopped pid is continued and judged in the next round.
- **Only from a run's own start.** A trusted start sweeps only when a
  record says a run of its repository was not proved clean, and only from
  that run's start. Boxes share the box uid by default (ADR 0015), and every
  box's kiln and the box user's docker VM hang off launchd, so a sweep from
  anything earlier stops them (a sibling box restarted after this kiln
  would be killed again after every restart). A record from before the
  machine last booted (`kern.boottime`) names a run nothing of which is
  alive: it is dropped unswept, and the scheduled-job check still runs. A
  kiln that died without a reboot leaves a record whose sweep stops the
  sibling boxes started since, once (#262).
- **Scheduled work.** A sweep stops what runs, not what fires later. Trusted
  runs refuse while the box user has a crontab entry, a queued `at` job, or
  a job in its launchd domain (`user/<uid>`) loaded from anything but a
  root-owned plist; so does the end of the untrusted run. The run's end and
  a trusted start sweep, check, then sweep again, so what a job started
  while the check ran does not survive it (#292 review). A launchd job that
  exits while the check reads it is looked for again: gone, it is skipped;
  still listed, or when the domain cannot be read again, the check refuses
  (#291). A stock Mac's `/usr/lib/cron/cron.deny` names only Guest: add the
  box user to it.
- **Deferred writes.** The git guard keeps the hashes it took when an
  untrusted run started, and every trusted run compares against them, as
  the tool guard does for `PATH`. Whatever wrote after the run (a job that
  fired between checks, a container) stops the next trusted run. An
  operator's own edit of a watched file does too, until its record is
  deleted, as the refusal says. kiln's own write (`kiln box install` moving
  the remote to HTTPS) moves the baseline with it, and only when the
  baseline still held before it, so it launders nothing.

Nothing a process cannot shed marks it as the run's on macOS: kqueue's
`NOTE_TRACK` is unsupported, and an unprivileged process cannot start an
audit session. The uid is the boundary. **Residuals, decided:**

- **Detached containers.** A run without secrets can reach the box user's
  docker engine (`connect(2)` is not confined), and `docker run -d` with the
  clone mounted runs inside the engine's VM: no sweep sees it, and on Linux
  it is outside the Landlock domain. kiln does not stop containers by
  creation time, as the engine is shared by every box of the user and that
  would stop other boxes' trusted builds. A trusted run does not start
  while any container that runs, or that the engine can restart (a restart
  policy other than `no`), can write the clone, a directory above or inside
  it, the user's git configuration, a `PATH` directory the box user can
  write, or kiln's records and cache, through a writable bind mount or a
  local volume bound to one of them (`o=bind`, `device=`); nor while any
  container runs privileged, in the host's pid namespace, with capabilities
  or devices added, or with the engine's socket mounted, read-only too (on
  colima and Lima the engine's VM mounts `/Users`) (`containerguard`,
  #262): it names the container, and starts once it is gone. The engine is
  pinned by `kiln box install`: `DOCKER_HOST`, or the installing shell's
  current context's endpoint, written into the unit as `DOCKER_HOST` and
  recorded as `KILN_DOCKER_ENGINE` (root's unit for a `--user` box). Boot
  takes only the unit's and never reads a docker context: a run can switch
  `currentContext` in `~/.docker` (or remove it) and force a restart, and
  a re-pin would land on a default socket that, on a colima Mac, does not
  exist and would read as no engine. A `DOCKER_HOST` other than the
  recorded one refuses, and so does a box unit installed before the record
  (install it again). The check asks that engine alone, with a docker
  configuration of kiln's own. An engine the box chose (anything but the
  default socket) refuses while it cannot be reached, since a run can
  unlink its socket and leave its containers running; only the default
  endpoint being down, or a box installed without a docker CLI, means no
  container. Any other answer kiln cannot read refuses. Not covered: what
  such a container wrote before it exited, beyond a watched git file or
  `PATH` (the guards' kept hashes); one that rewrote a watched file and its
  record together; volumes of a driver other than `local` or a volume
  plugin (sshfs, for example), and containers of runtimes the docker CLI
  does not list (containerd's own namespaces, nerdctl, k3s); a run that
  starts an engine of its own; on a box running as the operator, a run that
  rewrites the box's own unit, which the operator's uid can write (the
  known same-uid gap); and, on a shared uid, a process that replaces the
  pinned engine's socket (a run's leftover is swept first on a box with its
  own user, #237). Follow-up: #262.
- **One uid for several boxes.** Boxes of the same user (`_kiln`) share the
  uid, so a sweep after one box's untrusted run stops a detached helper
  another box's trusted run started meanwhile (a build daemon), and that
  build may fail. A shared uid also lets one box's untrusted run write into
  another box's clone ([threat model](threat-model.md)). A user per box
  removes both (#262, ADR 0017: `kiln box install --user auto` installs a box
  as its own `_kiln-<name>`).
- **Record deletion: observed, not yet ended.** The sweep record is in the
  box user's cache, so a run can delete it, and a process it left behind
  then outlives every record-based sweep. The guards' records can be deleted
  the same way (#167); their kept hashes still catch what such a process
  writes to watched git files or `PATH`. Every trusted start therefore also
  sweeps **without a record**, where no other run of the user can be alive:
  - **Where:** inside a shared user's run lock, or on a box whose user's
    only box unit is the one this kiln runs under (read from the units with
    plutil at run time, so a kiln started by hand beside the box doesn't
    count as the box). Never on the operator's account.
  - **What:** every process of the box user that hangs off launchd, but
    kiln's own ancestry and work, the pinned engine's process tree (found
    from the process serving its socket) and the system's own agents (from
    root-owned plists).
  - **Observe mode, the default:** it logs one line per process it would end
    (pid, name, start time, why; never arguments or environment), and one
    per process it spares as the engine's (with the tree's root) or as a
    system agent's. It ends none. What it can't read, whether the box is
    alone included, is logged and keeps nothing out.
  - **End mode** (`KILN_SWEEP_UNRECORDED=end` in the box's unit, never read
    from the clone) ends them, runs the scheduled-job check again after
    ending anything, and keeps the trusted run out, with nothing signalled,
    whenever it can't read something.
  - **End mode never runs with a docker engine pinned.** Nothing ties the
    engine to what a run can't replace: its socket is in the box user's
    home, where a run can serve its own, and its program is one a run can
    start too. With an engine pinned, end mode keeps trusted runs out and
    says so. It only works on a box without an engine. `kiln doctor` says
    which mode is on, and warns where end mode keeps runs out or has no
    effect.

  End mode is switched on only for a box without an engine, once it has
  moved to its own user and its log shows, over some days, only leftovers.
  For a box with an engine this stays open (#262).
- A job in the box user's launchd domain that respawns is refused, not
  removed: the operator removes it.

## Fail closed on "I don't know"

Kiln asks GitHub whether a pull request head lives in the same repository.
Every way that question can fail resolves to **fork**:

- no `GITHUB_TOKEN` → fork
- the API call failed → fork
- `head.repo` is null (the fork was deleted) → fork
- `kiln run --event pull_request` with no `--pr` number, and no `--ref refs/pull/N/head` to read one from → fork
- kilnd `POST /v1/run` with `event: pull_request`, no `pr`, and no `refs/pull/N/head` ref → fork

The conservative guess costs a re-prove. The permissive guess hands a stranger
the operator's registry credentials.

`--fork` is a floor, never a ceiling: passing it forces untrusted handling, and
nothing — not the API, not a token appearing later — turns it back off.

## The provenance skip

Skipping the re-prove requires **both** conditions:

1. The policy permits it (see the matrix).
2. `warden verify --commit <sha> --require-signed --key $KILN_TRUSTED_KEYS`
   exits zero.

`KILN_TRUSTED_KEYS` is read from the operator's environment and never from the
repository. With no keys pinned, Kiln does not skip at all — it does not run an
unpinned verify, because `warden verify` without `--key` will happily validate
a note signed by any key, including one the pull request author generated five
minutes ago.

A skipped prove concludes the `Kiln / Prove` check as **success**, not
`skipped`. The commit *is* gated — by the note — and a branch protection rule
waiting on that check must be satisfied, or every provenance skip would block a
merge. The check summary says how it was satisfied, and the run ledger records
`prove_skipped: true`, so an auditor can tell which runs executed the checks
and which inherited them.

### Tree-keyed reuse (`KILN_PROOF_KEY=tree`)

A box that opts in also lets a trusted proof of *another* commit with the same
tree stand in (#191, [ADR 0008](adr/0008-tree-keyed-proofs.md)). Only after the
commit's own note did not, only for a trusted head, and only when
`warden verify --proof-key tree` accepts it: same tree, same resolved policy,
warden version, tools, platform and runner identity, a pinned signer, a full
local proof, and no commit-scoped step. The runner identity hashes the
environment the gate runs with, so a same-repo pull request's isolated gate
and a push's gate are different runners.

The proven commit's note must be on the remote, exactly as the box verified
it, so anyone can check the reuse. A box with no remote therefore never
reuses a proof across commits, although a commit's own note only warns
there. When several commits share the tree and the one warden lends first
has no published note, kiln excludes it and asks again, up to 8 candidates
([ADR 0011](adr/0011-tree-reuse-tries-every-published-candidate.md)).

A fork's run never records a tree-scoped proof, is never offered one, and is
never signed with the box's warden key: its gate gets a fresh, empty
`WARDEN_CONFIG_DIR`, so warden signs with a throwaway key nobody pins, which is
what warden's tree reuse relies on to refuse a fork's proof. On a host without
confinement (macOS) a fork's code can still read files the box user can,
warden's key file included; that is the gap confinement closes, not this.

With warden v0.49.0 or later, a gate also gets one more directory of its own
for warden's step timings (`--timings-json`, #192), made fresh for each run
outside the worktree and removed after it. On Linux it is the one path a
confined gate may write beyond the worktree, its scratch, the untrusted Go
cache and the throwaway key's directory. kiln reads the file as hostile input
(`docs/operating.md`, step timings).

The ledger records the reuse as `proven_by: <commit>` beside `skipped`, and the
`Kiln / Prove` check names the proven commit.

### Merge-result proofs (`KILN_PROOF_KEY=equivalent`)

A box that lists `equivalent` in `KILN_PROOF_KEY` also lets the trusted proof
of a *merge result* stand in for the commit a forge's update-branch made from
the same head and base (#208, [ADR 0016](adr/0016-merge-result-proofs.md)).
The operator gates the merge result with `warden run pre-push --merge-result
origin/main`, which proves M′ = merge(H, B) and publishes it as
`refs/warden/merge/<M′>`; the forge's M differs from M′ only in its id,
message, author and dates.

Only after the commit's own note and the tree key did not stand, only for a
trusted head, and only when both of these accept it:

- `warden verify --proof-key equivalent` under the box's pinned keys
  (`KILN_TRUSTED_KEYS`, never the checkout's roster): a full, local run with
  no drifted dependencies, the same tree and ordered parents `[head, base]`, a
  base on the default branch's first-parent line, and no commit-scoped step
  (declared `commit_scoped:`, or a command visibly reading the commit) in the
  commit's or the base's configuration (warden ADR 0012);
- kiln's own check, read from git with replace refs off: the same tree, the
  same two parents in order (read with `cat-file`, so a forge-signed merge
  reads like any other), and a base parent on the first-parent line of the
  watched branch as the remote itself names it now (#220), never the clone;
  a commit main reaches only through a merge's second parent is not.

The proof rests on one note object, exactly as a tree reuse does: M′'s note as
the box held it before and after verify, verified itself as that object, and
the one the remote holds. Every refusal, and a warden too old to know the key,
runs the gate and is logged with its reason. A fork's run never borrows a
proof. The ledger records `proven_by: <M′>`, the `Kiln / Prove` check names
it, and no source summary is attached for the commit: the proof is M′'s.

The residual is warden's: a step that reads the commit's own metadata where
its command line does not show it (a script stamping `git rev-parse HEAD`) is
lent from M′ to M unless the repository declares it `commit_scoped:` (warden
ADR 0012 §4).

### Same-tree merges, counted dry (`KILN_SAME_TREE`)

A pull request merged with a merge commit while main had not moved gives a
merge commit with exactly its head's tree. [ADR 0021](adr/0021-same-tree-merge-reuses-its-parents-proof.md)
lets that head's proof stand in for the merge's gate, under seven conditions.
It is built in steps, and the first one **skips nothing**:

- **On by default:** `KILN_SAME_TREE=dry`. Every trusted push to the watched
  branch that runs its gate records in its run (`same_tree`) whether its
  same-tree parent's proof would have stood in, or which condition stopped
  it. `KILN_SAME_TREE=off` turns the count off. No value turns the reuse on
  yet.
- **What it checks now:**
  1. a parent with the commit's tree;
  2. the commit's first parent is an ancestor of that parent (read with
     `gitobj`, so hash-checked, no replace refs);
  3. the parent's note verifies under the pinned keys and is the one the
     remote holds;
  4. full scope, and every step the policy at the first parent runs
     (`warden verify --against … --require-reference-steps`).

  Condition 7 is the event itself. Conditions 5 and 6, the policy
  fingerprint, platform and tools, aren't recorded in a commit's note, so
  every count names them as unrecorded.
- **Where to read it:** the run log, the run's record, and
  `kiln status --stats`, which sums the window: how many pushes would have
  reused their parent's proof, the gate time that would have saved, and
  what stopped the others.
- **The gate runs either way.** A failure to check (no warden, a remote
  that can't be asked) is recorded as the condition it stopped at, never as
  an error of the run.

### Re-attested notes on a merge (`KILN_REATTESTED`)

warden can carry a pull request's gate over to its merge commit as a
re-attested note (`reattested_from` in the signed payload). A box decides
what it does with one; the setting is the box's, never the repository's.

- **`off`, the default:** a re-attested note does not stand in for the
  gate, which runs in full; the log says "re-attested notes are off on this
  box".
- **What kiln reads a note as:** a note skips a gate, or lends its proof,
  only when kiln reads it as warden's run record (warden writes it as
  JSON) and it names no re-attestation; a re-attestation is judged only
  against the watched branch, as below. A note kiln can't read that way,
  or can't read back after warden judged it, never skips. Its bytes are
  read once, at most 1 MiB, within one deadline for the whole
  verification.
- **`compare`:** a trusted push to the watched branch runs its full gate
  as always, and the gate decides the run. If the remote then holds a
  re-attested note for the commit, kiln judges it with the watched branch
  in place, as the box's clone tracks it, and records in the run
  (`reattested`) whether it would have stood in, and why. Only the note
  the remote held before the gate is judged: one that arrived or changed
  during the gate is recorded as such, not judged. Who may replace
  what: kiln itself pushes nothing over the remote's note; warden's own
  push may replace a re-attested note with the gate's full note, the
  stronger proof. The record then still judges the note the remote held
  before the gate: only when the gate passed and its own note is the
  run's confirmed proof (taken from the box's clone, as kiln takes it to
  publish it). A failed gate, or another publisher's note, never counts as
  that replacement: the record says the note changed, not judged. When
  the remote held a re-attested note before the gate, the run always
  records it: judged, or with the reason it wasn't (it changed, is gone,
  or couldn't be read). `compare`
  does not loosen what must pass, but it doesn't fail a run whose own
  gate passed because a verified re-attested note is already on the
  remote, on a trusted push to the watched branch; every other conflict
  fails as under `off`. `kiln status`
  and `kiln run` show the line, and the run record carries it; the log
  says it too.
- **Not while the branch is red:** the merge's first parent must carry
  this box's own green prove check on GitHub (below). A red full run leaves
  a red parent, so the next merge gates in full.
- **`accept`:** a trusted push to the watched branch whose remote holds a
  re-attested note needs no gate when that note, read once before the
  gate and judged exactly as `compare` judges it, stands:
  - it verifies against the watched branch's tip as GitHub gives it, in a
    repository of its own: the commit, the tip and their history are
    fetched from the box's clone and checked object by object on the way
    in. The source note the re-attestation names (warden's `source_note`),
    which warden reads to verify it, is copied in from the box's clone,
    its bytes hashed against its id; so is the commit it re-attests from
    (`reattested_from`), with its history, checked as the commit is: a
    squash merge reaches it from nowhere, and the box holds it as the
    pull request's head it built. A note whose source note or source
    commit the box doesn't hold, or that names its source note other than
    as one full object id, doesn't stand. When warden refuses a note, its own words are in the box's log;
    the run's reason stays kiln's;
  - the merge itself carries no failed prove check of this box, and at
    most one still running, this run's own (limit: if this run's own
    check couldn't be posted, an earlier unfinished one passes as it);
  - the merge's first parent carries this box's own `Kiln / Prove` checks,
    every one of them green, posted by its GitHub App (`KILN_GITHUB_APP_ID`, a number) and
    read in one bounded call. A red full run leaves a red parent, so the
    next merge gates in full; a note that stood in posts a green check of
    its own.

  The note is the run's proof, and `kiln status` says it stood in. Any doubt,
  and the run goes on as without a re-attested note, its full gate (or a
  proof key the box allows): no note, no answer from GitHub in time, a read that
  failed, the box holding another note for the commit, a retry, a note
  that doesn't verify or whose source can't be read, a run the commit's own plan doesn't provably govern, a plan
  that publishes from the branch or names it in full (`refs/heads/main`), a commit that
  failed on this branch before, or whose parent's last run here failed, or a commit warden posts its own status
  for. Pull requests, forks, tags and other
  branches are never skipped this way. The note must be on the remote
  before the box's tick: the box doesn't wait for one. `compare` records
  what these same rules decide, for a failed gate too.
- Any other value stops the box from starting.
- `kiln box install` carries the setting into the unit.

## Worktrees

Prove and publish each check the commit out into a fresh temp directory with
`git worktree add --detach`, and remove it afterwards — including when the run
fails, panics, or is cancelled (cleanup runs on a context detached from the
cancelled one, because that is exactly when it matters).

Without this, an uncommitted edit sitting in the operator's checkout would end
up inside a signed image, and the digest handed to RollOps would attest to a
commit that never contained the code it shipped.

## The webhook

A delivery must carry a valid `X-Hub-Signature-256`. Only the `sha256` scheme
is accepted — GitHub still sends a legacy `sha1` header, and accepting it would
let an attacker downgrade to a broken MAC by choosing which header to present.
Comparison is constant-time.

A server with **no** secret configured rejects every delivery with the same 401
as a forged one. An unsecured webhook endpoint is one that lets anybody on the
internet make a machine build and sign a commit of their choosing.

## The MCP surface

`kiln_run` with `event=pull_request` is always allowed: it produces no artifact
and holds no credential. `event=push` and `event=tag` are refused unless the
operator set `KILN_MCP_ALLOW_RUN=1`, because those are the runs that publish
and sign something real.
Allowed or not, the agent never decides which commit is a push. kiln checks
the claim against the clone with the same check kilnd uses for
`POST /v1/run`: the commit must be the tip of the branch the ref names, and a
tag must name the commit.

The refusal message names the variable. An agent told "internal error" has no
move except to give up or retry identically.

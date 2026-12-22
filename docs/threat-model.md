# Kiln threat model

- Status: v1, 2026-12-11, against `main` at `d27548c` (after #120, #128, #129, #130, #147).
- Refreshed 2026-12-20 against `main` at `34ad701` (after #294): the rows the
  ranked risks named now cite their fixes, and §5 lists what stays open.
- Method: STRIDE per trust boundary, read from the code rather than from the docs.
  Every control cites `file:line` and the test that covers it. **"Untested"
  marks an assumption**: something the code suggests but no test or
  reproduction has shown.
- Why: an independent audit (#65, #66) found that `POST /v1/run` let any
  `KILN_TOKEN` holder choose the trust event and publish any commit in the
  clone. That had been true since v0.1.0. Nobody found it by design, because
  nothing listed the places where a *caller's claim* turns into *authority*.
  This document is that list. A new surface, flag or credential means a new
  row here before it merges.

## How to read the ratings

Residual risk is rated after the existing controls, in two deployments:

- **Single-operator (S):** one person, one org, a handful of private or
  public repositories, boxes under launchd on the operator's Mac,
  `kiln app create` for the operator's own App.
- **Multi-org (M):** several orgs or many repositories per installation, a
  shared or org-level webhook secret, more people holding `KILN_TOKEN`, public
  repositories that accept fork PRs.

Likelihood (L) and impact (I) are each Low, Med or High. Impact is about the
published artifact and the credentials the box holds, not the box's
availability, unless the row says so.

## 1. System and assets

### Components

| Component | What it is | Code |
|---|---|---|
| **Box** | `kiln watch` under launchd (macOS) or a systemd user unit, one per repository, on the operator's machine. It runs as the operator, or, after `kiln box install --user` and the owner's migration, as a dedicated box user under a LaunchDaemon or system unit (ADR 0015). Polls the forge, fetches heads into its clone, runs each job in a disposable worktree. | `internal/application/watch/watch.go`, `internal/interfaces/cli/box.go` |
| **Worktree** | `git worktree add --detach --force` of the box clone into a temp dir, removed afterwards. Isolation from the operator's working copy, **not a sandbox** (SECURITY.md). | `internal/infrastructure/worktree/worktree.go:68,120` |
| **Gate** | `warden run pre-push --attest-only` in the worktree (`.warden.yaml` is read from the commit), plus optional `prove.setup` and `nox scan`. | `internal/infrastructure/prove/prove.go:54-142` |
| **Engine** | One phase sequence for every surface: isolate, prove (or skip), publish, tasks. | `internal/application/engine/engine.go:152-203` |
| **Isolation policy** | Pure function from (event, fork) to {Secrets, Publish, Skip, Dependencies}. | `internal/domain/isolation/isolation.go:90-104` |
| **kilnd** | Optional HTTP surface: `POST /v1/run`, `GET /v1/runs[/{id}]`, `POST /v1/github/webhook`, probes. Default `127.0.0.1:8088`. | `internal/interfaces/daemon/daemon.go`, `internal/infrastructure/envconfig/envconfig.go:24` |
| **MCP** | `kiln mcp` over stdio: `doctor`, `status`, `kiln_run`. Push and tag need `KILN_MCP_ALLOW_RUN=1`. | `internal/interfaces/mcpsrv/mcpsrv.go:202-228`, `internal/interfaces/cli/mcp.go:177-217` |
| **Publishers** | Docker or buildx push, then cosign sign, SLSA provenance, optional SBOM, carried warden VSA. goreleaser for binaries. | `internal/infrastructure/publish/publish.go`, `goreleaser.go` |
| **Tasks / proposals** | Pipeline automation after publish. Proposing tasks commit and force-push a `kiln/` branch and open a PR. Scheduled tasks fire on the watched branch. | `internal/infrastructure/task/propose.go:23-79`, `internal/application/engine/engine.go:587-640` |
| **`kiln app create`** | GitHub App manifest flow on a loopback listener. Writes the App key to a new `0600` file. | `internal/interfaces/cli/app.go`, `internal/infrastructure/github/manifest.go` |
| **`kiln verify`** | Consumer-side check of a digest against a `VerificationPolicy`: signature, builder, carried source verdict, commit join. | `internal/infrastructure/verify/verify.go`, `internal/domain/policy/policy.go` |
| **RollOps handoff** | ADR 0002 option B: rollopsd's image watch runs the same verification and only then registers the artifact and release. Kiln holds no RollOps credential. | `docs/adr/0002-kiln-rollops-handoff.md` |

### Assets

| # | Asset | Where it lives | Who should reach it |
|---|---|---|---|
| A1 | **Cosign signing identity**: a key file or KMS URI (`KILN_COSIGN_KEY`), or keyless OIDC; or a repository key, `sops://` plus the box's age identity in the keychain (`KILN_SIGNING_IDENTITY`, [ADR 0012](adr/0012-per-repository-signing-keys-under-sops-and-age.md)) | Path or URI in the plist (`boxenv.go:27`). PEM bodies refused at startup (`envconfig/cosignkey.go:43`); an age identity in `KILN_SIGNING_IDENTITY` likewise (`signingkey.ParseIdentityRef`). A repository key is read from the commit with replace refs off (`execx.hardenedGitConfig`), decrypted in-process before the build to check it and again after the push, signs only if its public key is pinned (`KILN_SIGNING_KEY_FINGERPRINT`, `signingkey.Source.pinned`), and reaches cosign only on fd 3 (`publish.cosignSign`, `signingkey.Key.Pipe`) | Publish phase of push and tag runs. **Same uid:** any process of the box user can read the identity through `security` or run kiln as a deputy (ADR 0012, S3) |
| A2 | **Warden signing key** and **`KILN_TRUSTED_KEYS`** (the pinned verifier keys) | Warden's own key store on the box. Trusted keys in the plist. | Gate on trusted runs. Keys are public but must not be swappable by a head (`execx.go:252-254`). |
| A3 | **GitHub App private key** (`KILN_GITHUB_APP_KEY_FILE`) and **installation tokens** | `0600` file written by `kiln app create` (`app.go:269-290`). Tokens minted in-process (`github/app.go:90-95`). | The kiln process; goreleaser on tags (`goreleaser.go:175-183`) |
| A4 | **Stored GitHub token** (`kiln login`) | macOS keychain, ACL'd to the kiln binary (`credstore.go:185-225`), or a `0600` file elsewhere | The kiln process |
| A5 | **Registry credentials** | Docker's credential store or `~/.docker/config.json`; `DOCKER_*` env | Publish phase |
| A6 | **`KILN_TOKEN`** and **`KILN_WEBHOOK_SECRET`** | kilnd's environment | kilnd |
| A7 | **Published artifacts**: image digest, `sha-`/semver/`latest` tags, signature, SLSA provenance, SBOM, carried VSA | Registry | Consumers; RollOps admission |
| A8 | **Source of truth**: the watched branch, tags, `refs/notes/warden` on the remote | Forge | Repo writers through review; kiln writes only `kiln/*` (`write/write.go:16,23`) |
| A9 | **The box itself**: the clone and its `.git`, the Go build cache, materialized dependency dirs, the kiln and warden binaries, the launchd plist, the run ledger | Operator's user account, or the box user's (ADR 0015) | The box user, and only kiln's trusted phases |

## 2. Data flow and trust boundaries

```mermaid
flowchart LR
  subgraph Internet["Untrusted: internet"]
    FA["Fork PR author"]
    WR["Repo writer"]
  end

  subgraph Forge["GitHub (forge)"]
    REPO[("Repository<br/>branches, tags,<br/>refs/pull/*, notes")]
    API["REST API<br/>PR fork-ness, checks"]
    HOOK["Webhook sender"]
  end

  subgraph Operator["Operator"]
    OP["Operator shell<br/>kiln app create, box install,<br/>kiln run, kiln login"]
    AG["MCP agent"]
    TH["KILN_TOKEN holder"]
  end

  subgraph Box["Box: operator's user account"]
    W["kiln watch<br/>(launchd)"]
    D["kilnd<br/>HTTP :8088"]
    E["Engine +<br/>isolation policy"]
    CL[("Box clone + .git<br/>GOCACHE, deps")]
    WT["Worktree:<br/>gate / tasks<br/>(repo-authored code)"]
    PUB["Publish:<br/>docker, cosign,<br/>goreleaser"]
    SEC[("Secrets: App key,<br/>cosign key, registry,<br/>keychain token")]
  end

  REG[("OCI registry")]
  RO["rollopsd<br/>verify-then-register"]

  FA -- "B2: PR head code" --> REPO
  WR -- "push / PR" --> REPO
  REPO -- "B1: fetch" --> W
  API -- "B1: fork-ness" --> W
  HOOK -- "B1: HMAC delivery" --> D
  TH -- "B3: bearer" --> D
  AG -- "B3: stdio" --> E
  OP -- "B6" --> Box
  W --> E
  D --> E
  E --> WT
  WT -. "B2: same uid" .-> CL
  WT -. "B2: same uid" .-> SEC
  E --> PUB
  PUB -- "B4: push + sign" --> REG
  PUB -- "checks, kiln/* branches" --> REPO
  REG -- "B5: digest" --> RO
```

| Boundary | Crosses | What has to hold |
|---|---|---|
| **B1 Forge → box** | Fetched refs, API answers, webhook deliveries | Authority comes from what the forge proves (ref position, HMAC, API fork-ness), never from a payload field the sender controls |
| **B2 Fork PR code → box** | Attacker-authored code executing in a worktree | It holds no credential, and nothing it writes is read later by a trusted run |
| **B3 kilnd / MCP caller → engine** | A caller's event, ref, SHA and PR number | A claim is checked against the clone before it becomes push or tag authority |
| **B4 Box → registry** | Image, signature, attestations | Nothing unsigned is pushed. The signature, provenance and VSA name the commit that was built. |
| **B5 Box → rollopsd admission** | A digest in a registry, and nothing else | The consumer can tell a release artifact from any other kiln-built one, from signed evidence alone |
| **B6 Operator → box** | Environment, plist, App registration, keys | Credentials are stored as references or in OS stores, never in repository-controlled files |
| **B7 Kiln repository → GitHub release consumers** | Version tag, release workflow OIDC identity, signed checksum manifest | Consumers can verify that the release workflow signed the manifest for the exact tag they downloaded |

## 3. Actors

| Actor | Starts with | Wants |
|---|---|---|
| **Fork PR author** | Ability to open a PR (anyone, on a public repo) | Code execution on the box, credentials, a signed artifact of their code |
| **Repo writer** | Push to non-protected branches; same-repo PRs | Ship unreviewed code past branch protection |
| **Token holder** | `KILN_TOKEN` (kilnd), or an MCP client with `KILN_MCP_ALLOW_RUN=1` | Publish authority over a commit of their choice |
| **Compromised dependency or base image** | Runs inside a *trusted* gate or build, with secrets | Exfiltrate credentials; tamper with the artifact |
| **Another process on the box** | Same uid, or another box's gate running concurrently | Tamper with state a trusted run reads (cache, clone, local images) |
| **Malicious `.kiln.yaml`** | Content of the pipeline file | Route publish to an untrusted event, add a proposing task, change `materialize` or `setup` |

`.kiln.yaml` is read from the **box checkout**, not from the commit being
built (`internal/boot/boot.go:253`). A fork can't supply it. Split 4 of #66
(#131) adds an opt-in commit-sourced mode, and its threat analysis belongs to
that PR's ADR 0005. A writer who changes `.kiln.yaml` on the watched branch is
inside the trust boundary, and so is review.

## 4. STRIDE per boundary

Columns: threat, actor, existing control (`file:line`), test, residual risk
(S/M = single-operator/multi-org, as L/I), and follow-up.

### B1 Forge → box

| ID | Threat | Actor | Control | Test | Residual S | Residual M | Follow-up |
|---|---|---|---|---|---|---|---|
| B1-S1 | Forged webhook delivery triggers a build | Internet | HMAC-SHA256 only; missing secret = 401 (`github/webhook.go:34-53`); constant-time compare | `daemon_test.go:302,314,328`, `webhook_test.go:48,58` | L/Low · I/High | L/Low · I/High | — |
| B1-S2 | Delivery from **another repository** sharing the secret builds a SHA in this clone with push authority | Repo writer elsewhere | A delivery for another repository is ignored (202): its repository is matched against the box's own (`RepoName()`, case-insensitively), and a box that cannot name its repository ignores every delivery (`daemon.admitDelivery`, #151) | `daemon/pushauthority_test.go` `TestWebhookPushAuthority` (another repository, a case-different name; red before) | L/Low · I/High | L/Low · I/High | #144 (fixed by #151) |
| B1-E1 | Push to **any branch** via webhook gets Secrets+Publish and moves `:latest` | Repo writer | Push authority is the watched branch's tip of the box's own repository: a webhook push to any other branch is ignored (202), as `watch` ignores it (#151); pushes and tags go through `boot.CheckClaim` (#153) | `daemon/pushauthority_test.go` `TestWebhookPushAuthority` (an unwatched branch; red before) | L/Low · I/High | L/Low · I/High | #144 (fixed by #151, #153) |
| B1-T1 | Replay of a captured old delivery rebuilds an old commit and moves `:latest` back | Network attacker | Loopback default (`envconfig.go:24`); TLS by a fronting proxy (**assumption**, kiln serves plain HTTP: `cmd/kilnd/main.go:75`). A replayed delivery is checked like any claim (`boot.CheckClaim`): a push must be the branch's tip, so an old one rebuilds nothing (#153), and `:latest` and version tags move only for the tip (#158). There is no delivery-ID dedupe | `daemon/pushauthority_test.go`, `publish/tip_test.go` `TestMovableIsTheTipOrATag` (real git) and `TestLatestMovesOnlyForTheBranchTip` | L/Low · I/Med | L/Low · I/Med | #144 (fixed by #153, #158) |
| B1-S3 | PR fork-ness misreported, so a fork is treated as same-repo: by the API, or by asking another repository, which the clone named (rewrite `remote.origin.url`, add an `insteadOf`, point `.git/commondir` at a `.git` of the gate's own) so pull request N is looked up where it is the repository's own | Fork PR author | API fork-ness, null head repo = fork (`github/github.go:313-318`); every failure = fork (`ResolvePullFork`); payload fork-ness for webhooks. The repository asked (`deps.Repo`, which also admits webhook deliveries, receives Checks and proposals, and names the source in provenance) comes only from the operator's settings, as the pinned remote does (B2-T4): a github.com `KILN_REMOTE_URLS` entry or `KILN_REMOTE_URL`, else `GITHUB_REPOSITORY`; two that disagree name none, and none means checks off and every pull request a fork. The clone is never read for it; doctor only reports when the clone's URL differs. `kiln box list` and `--box auto` name a box by its unit's settings, not its clone's origin (#236) | `boot_test.go:214,222`, `watch_test.go:387,446`, `closedpr_test.go:29`, `boot/repo_test.go` (a planted `remote.origin.url`, `insteadOf` and `commondir` before boot: the operator's repository or none, and pull request 7 is looked up in the operator's repository), `cli/boxes_test.go` (`TestABoxIsNamedByItsUnitNotItsClone`): red before | L/Low · I/Med | L/Low · I/Med | **#236** |
| B1-I1 | Unknown PR number becomes same-repo | Token holder | No number = fork on every surface (`daemon.go:360-373`, #129; `cli/mcp.go:192-200`; `cli/run.go:121-134`) | `runtrust_test.go:17` | L/Low · I/Med | L/Low · I/Med | — |

### B2 Fork PR code → box

This boundary is where most of the residual risk sits. The isolation matrix
holds (`isolation_test.go:7`), but it governs *environment variables* and
*phases*. The gate still runs as the box user, with the box's filesystem.

| ID | Threat | Actor | Control | Test | Residual S | Residual M | Follow-up |
|---|---|---|---|---|---|---|---|
| B2-I1 | Read secrets from the environment | Fork PR author | Denylist scrub + `KILN_ISOLATED=1` (`execx.go:240-305`, `prove.go:181-199`); applied to gate, scan, setup and tasks (`task/task.go:71-76`). The denylist also names `KILN_SIGNING_IDENTITY` and sops's `SOPS_AGE_KEY`, `SOPS_AGE_KEY_FILE` and `SOPS_AGE_KEY_CMD`, each a way to the age identity that opens repository keys ([ADR 0012](adr/0012-per-repository-signing-keys-under-sops-and-age.md)) | `execx_test.go:79`, `scrub_more_test.go` (`TestScrubCoversSopsAgeIdentities`), `prove_test.go:179,211,461`, `engine_test.go:172` | L/Low · I/High | L/Low · I/High | #132 (split 6a: credential-file paths, DSNs) |
| B2-I2 | Read the **box's own** secrets from disk: App key, cosign key file or age identity, `~/.docker/config.json`, `0600` token file, warden key (the operator's: B2-I3) | Fork PR author | macOS keychain ACL on the kiln token only (`credstore.go:185-225`). **Linux:** every command of a run without secrets runs under Landlock: it writes only its worktree, a scratch HOME/TMPDIR and the untrusted Go cache, and reads only system and toolchain directories, PATH and the clone's `.git`; never the box user's home (`execx/confine.go`, `confine_linux.go`; split 7) | `confine_linux_test.go` (secret file, `/proc/<kiln>/environ`), run by the required CI job `Landlock` | L/Low · I/High on macOS once a maintainer approved the head (#149), but an approved run reads the box's own secrets from disk; L/Low · I/High on Linux with Landlock | L/Low · I/High on macOS (approval); L/Low · I/High on Linux | #140 (admission, fixed by #149); macOS has no Landlock equivalent: a box user of its own (ADR 0015, 0017) bounds an approved run to that box's secrets |
| B2-I3 | Read the **operator's** credentials: `~/.kube` (production context), `~/.aws`, `~/.config/gcloud`, `~/.azure` (and mint cluster access from them), `~/.ssh`, `~/.config/gh`, the login keychain | Fork PR author; any build step | `KUBECONFIG=/dev/null` for every child stops an accidental fallback only (#181, #225). **Box user** (ADR 0015): the box runs as a dedicated user under a LaunchDaemon with `UserName` (Linux: system unit with `User=`, `ProtectHome=yes`); the operator's home is closed (`chmod 700`), and the migration script (fixed `PATH`, absolute commands, root never changing a path a user controls, cut-over last with rollback on failure) checks as the box user that none of these is reachable before the box moves; it never copies a credential from these directories (through a symlink either) or a copy of `~/.kube/config`, and refuses a unit program that is not a plain absolute path (`ExecStart=+…` would run as root); kiln opens the box log itself, as the box user, with `O_NOFOLLOW`, so no init system opens a file in the box's checkout as root. `kiln doctor` warns about a box that runs as the operator, and as the box user probes every other home. kiln never runs `sudo`: `kiln box install --user` writes the script (`cli/boxuser.go`, `cli/doctor_boxuser.go`). The box user must not use the operator's Docker Desktop, which mounts `/Users` into containers as the operator | `cli/boxuser_test.go`: the script names no command by name, fixes `PATH`, never lets root change a user-controlled path, cuts over last under the box lock and rolls back; plans with a program like `+/tmp/evil` or a credential from `~/.kube`, `~/.ssh` or a symlink into `~/.aws` are refused; `openBoxLog` refuses a planted `box.log` symlink; an untrusted run (scrubbed env, box HOME) reads every planted credential in an open operator home and none in a closed one (mode 000 stands in for another uid's 0700 home: no root in tests); the script's order, valid `sh`, no deletion; the unit never names the operator's home; doctor's warnings | **L/High · I/High** while a box runs as the operator (macOS); **L/Low · I/High** once every box has moved, for credentials inside the closed home; part-way, a fork of an operator box can replace tools in operator-writable `PATH` directories the box user runs (doctor and the script warn) | L/Low · I/High once every box has moved | **#227**. Not covered by a test with a real second uid: the script's boundary check and doctor as the box user verify it on the machine |
| B2-E1 | Plant `.git/hooks/*` or `.git/config` (a filter driver, `credential.helper`, `core.sshCommand`, an include, `url.*.insteadOf`…) in the shared clone or the user's global git config; next push run executes it **with secrets** | Fork PR author | Hooks and fsmonitor off for every git kiln starts (`execx/hardengit.go`, #150). Every run without secrets is watched: `.git/config`, `config.worktree`, `info/attributes`, `info/grafts`, `commondir` (which points git at another directory's config, #220), `objects/info/alternates`, `shallow`, each existing worktree's `commondir`, `gitdir` and `config.worktree` and each submodule's `config`, the global config and the files their includes name are recorded before by `lstat` type, symlink target and content hash, and anything changed is restored by rename (never through a link: the content and the guard's record go through the handle of an exclusively created temporary file, synced, and a file swapped in under its name is refused, #266: `gitguard/tempfile_test.go`, red before) and fails the run; the hashes outlive the run, and a trusted or scheduled run refuses to start while they show a change, whether the run did not finish or something it left behind (a scheduled job, a detached container) wrote later, on this box or (for the global files) another box of the same user and `KILN_GITGUARD_DIR`, which must be absolute (`kiln doctor` warns about boxes of one user with different ones, #266) (`infrastructure/gitguard`, engine `guarded`, #141, #237 review: `TestAChangeAfterAFinishedRunStopsTheNextTrustedRun`, red before). On Linux, Landlock also keeps `.git` read-only for those runs (#159). A checkout runs no filter driver (`filter.<name>.smudge`, `.process`, `.required`) the clone's or the user's configuration names, whatever the name: `git worktree add --no-checkout`, then `read-tree -u` through a git directory of kiln's own, private to the checkout (the clone's objects through alternates; no global or system configuration, no system attributes, `core.attributesFile=/dev/null` against `$XDG_CONFIG_HOME/git/attributes`; kiln-written config), so only the commit's own `.gitattributes` apply and only kiln's drivers run: none (an LFS path is its pointer, which the run's log and `kiln doctor` say), or with `KILN_GIT_FILTERS=lfs` the git-lfs pinned at boot as one `filter-process`, asking the pinned remote (#238). **Residual:** the private directory is in the box user's temporary directory, so a process an untrusted run left behind can race it between its creation and the checkout (#237: stopped before the guards compare on a macOS box with its own user; open on a box running as the operator); git that a trusted run's tools start later in the worktree (warden, goreleaser: `git status`, `git diff`, `git add`) still reads the clone's configuration, so a clean filter or a diff driver (`textconv`, `diff.external`) written after the guard finished can run there (#237: on a macOS box with its own user no process of the run outlives the guard's check, no job it scheduled stays (trusted runs refuse while the box user has a crontab, `at` job or self-loaded launchd job), and a later write to a watched file stops the next trusted run; a detached container on the box's docker engine is not swept, but a trusted run does not start while one can write the clone, the git configuration, `PATH` or kiln's records, by a writable mount or bind-backed volume, or runs privileged, host-pid, with caps, devices or the engine's socket, on the engine `kiln box install` pinned into the unit (`containerguard`, #262); open on a box running as the operator); git-lfs gets no kiln token, so a private repository's LFS objects cannot be fetched and its checkout fails | `cli/gitguard_test.go` (real git: a planted smudge filter, repository and global, never runs in the next push run; red before), `gitguard_test.go`, `engine/gitguard_test.go`, `worktree/filter_test.go` (real git: a smudge, process or required driver for the commit's own attribute or the `lfs` name, one named through `info/attributes`, `core.attributesFile`, an include, the user's `~/.gitconfig` or `$XDG_CONFIG_HOME/git/config`, never runs in a checkout, and an `eol=crlf` in `$XDG_CONFIG_HOME/git/attributes` changes no byte; red before; a repository path with a space; an allowed LFS runs the pinned binary once, as `filter-process`, against the pinned remote; LFS pointers are warned about), `cli/doctorlfs_test.go` | L/Low · I/High | L/Low · I/High | **#238** (#141 closed) |
| B2-T3 | Swap what a trusted run builds or signs through the shared clone's object database: a replace ref (`git replace`, under `refs/replace/` or wherever `GIT_REPLACE_REF_BASE` points) makes `worktree add`, `cat-file`, `show`, `archive` and `rev-parse <sha>^{tree}` answer with another object; `.git/info/grafts` gives a commit other parents, changing history, diff bases and first-parent checks | Fork PR author | Every git kiln starts goes through `execx`, whose `HardenGit` sets `core.useReplaceRefs=false` (#184) and `GIT_NO_REPLACE_OBJECTS=1`, drops an inherited `GIT_REPLACE_REF_BASE`, and sets `GIT_GRAFT_FILE=/dev/null` (`core.useReplaceRefs` and `GIT_NO_REPLACE_OBJECTS` leave grafts on). warden and goreleaser run the git CLI and inherit that environment; neither links go-git or libgit2. The gitguard (B2-E1) also watches `.git/info/grafts` and restores one an untrusted run wrote. Replace refs are not refused or stripped: neutralised for every git in the chain, they are inert (#228) | `worktree/replace_test.go` (real git: a replaced blob, tree, commit and a `GIT_REPLACE_REF_BASE` ref leave the trusted worktree, archive digest and tree id the commit's own; a graft leaves its history its own), `pipelinefile/replace_test.go` (the commit's `.kiln.yaml`; a graft cannot put a commit on the watched ref's first-parent line, which it did before), `execx/hardengit_test.go`, `gitguard_test.go`, `arch/gitexec_test.go` (no git outside `execx`) | L/Low · I/High | L/Low · I/High | **#228**. Residual: a tool that reads the object database through a library honouring replace refs or grafts, or that resets its environment; none is in kiln's chain today, and `arch/gitexec_test.go` keeps kiln's own git in `execx` |
| B2-T1 | Poison the shared Go build cache, which a tag's goreleaser build reads | Fork PR author | Runs without secrets (fork gates, same-repo pull requests, scrubbed tasks) use an untrusted Go cache (`gocache.UntrustedDir`) that trusted builds never read; boot claims both or neither, so an untrusted run never falls back to the trusted one (#152). Each box has its own trusted and untrusted cache (`gocache.BoxDir`), so one repository's builds never feed another's release (#157) | `prove/gocache_test.go` `TestAForkGateUsesKilnsGoCacheWithoutSecrets`, `task/gocache_test.go`, `boot/gocachebox_test.go` `TestTwoBoxesNeverShareAGoCache` (red before) | L/Low · I/High | L/Low · I/High | #142 (fixed by #152, #157) |
| B2-T2 | Same-repo PR writes through hard-linked `node_modules` into the next push build | Repo writer | Fork gets no deps (`materialize.go`); only runs that hold secrets get hard-linked dependency directories; every other run gets copies, so a gate's write never reaches the clone a signed build reads (#152) | `prove/materialize_test.go` `TestAMaterializedFileWrittenInTheWorktreeLeavesTheCloneUntouched` (red before) | L/Low · I/High | L/Low · I/High | #142 (fixed by #152) |
| B2-T4 | Make a trusted decision read a commit of the attacker's from the shared clone: rewrite refs (`refs/remotes/<remote>/<branch>`, `refs/heads/*`, `refs/tags/*`, a parked `refs/kiln/pr/N`), or redirect the remote itself (`.git/commondir` to a `.git` of the gate's own, `.git/config`, an `insteadOf`), so a push or tag claim is granted (kilnd `POST /v1/run`, MCP `kiln_run`), the watch discovers the commit as the push or a tag, ADR 0009 runs its `.kiln.yaml`, `:latest` moves to it, or a same-repo pull request's job builds a fork's commit without the fork's approval. Or retarget a symbolic commit-ish (`main`, a tag) between a claim's check and the build | Fork / same-repo PR author | Every such decision asks the remote at the moment it is made (`remoteref`). The URL comes only from the operator's settings: the directory's `KILN_REMOTE_URLS` entry, `KILN_REMOTE_URL` (which `kiln box install` records in the unit), or `GITHUB_REPOSITORY`, never from the clone (a GitHub URL as `https://github.com/<owner>/<repo>.git`). `git ls-remote` runs from `/` with no system or global configuration, no `GIT_` variables but the token runner's (https only; ssh gets the plain runner and `ssh -F /dev/null`), only the pinned URL's protocol, a 30 s timeout, and once per watch tick. Users: `boot.CheckClaim`, `gitcli.HeadSHA`/`Tags`/`RemotePullRefs`, `watch.pullJobs` (the remote's `refs/pull/N/head`), `pipelinefile.Checkout.OnRef`/`Behind`, `publish.movable`, doctor's `keyCommit`. A remote that cannot be asked grants nothing, moves nothing, and runs the checkout's pipeline. A claim returns the full object id it checked, and kilnd and MCP build exactly that (a push or tag job with anything else is refused). The clone supplies the objects; replace refs and grafts are off (B2-T3), but git does not hash-check an object it reads, so on macOS an untrusted run can substitute objects under their ids (#241). A checkout therefore never reads the clone's objects: its private git directory gets a store of its own holding exactly the commit's objects, whose index `index-pack` computes from the bytes, so a substituted loose file or a pack whose `.idx` lies comes out under another id and the checkout refuses; and every kiln git has `core.commitGraph=false`, `core.multiPackIndex=false` and `GIT_NO_LAZY_FETCH=1`, so a planted commit-graph or multi-pack-index answers nothing and a planted promisor remote is never contacted (`worktree/checkout.go`, `execx/hardengit.go`; `worktree/substitute_test.go`: a loose blob and a self-consistent forged pack each refused by `read-tree` on the commit's own missing blob, a lazy fetch never made; red before). kiln's own reads that decide a trusted run hash every object themselves (`gitobj`): the governing `.kiln.yaml`, `.warden.yaml`, the history behind a not-applicable task, the equivalent key's merge and first-parent line, and the tree key's own tree check (`Tree.SameTree`: warden compares trees as the clone shows them) (`provenance/tree_test.go` `TestSameTreeReadsVerifiedCommits`, `engine/treekey_test.go` `TestATreeReuseNeedsKilnsOwnTreeCheck`, `pipelinefile/commit_test.go`, `provenance/republish_test.go`, `task/applicable_test.go`, `provenance/equivalent_test.go`, `gitobj/gitobj_test.go`; each consumer test red before). Tools that read the clone after the checkout (warden's history and diff steps, goreleaser's `git describe`) still read its objects; they do not change the build's files. And the git guard restores a planted `commondir`, `alternates` or `shallow` (B2-E1). `deps.Repo` comes from the same settings (B1-S3, #236). **Residual:** a process that leaves its process group outlives the run and the guard's check on a macOS box running as the operator (#237); on a box with its own user it is stopped before the guards compare (`infrastructure/procsweep`, engine `guarded`; only kiln or an older box-user process holds one, a pid is killed only while a fresh listing still shows the same process, and a trusted start sweeps only from a pending record's run start, so other boxes of a shared uid survive), a sweep that cannot prove the box clean keeps trusted runs out, and so does any crontab, `at` job or self-loaded launchd job of the box user (`procsweep/scheduled.go`; `rule_test.go`, `sweep_test.go`, `scheduled_test.go`, each red before); a detached container on the box's docker engine (a trusted run waits while one can write the clone, the git configuration, `PATH` or kiln's records, or reaches the host past its mounts, on the engine `kiln box install` pinned into the unit, whatever context a run switches to before a restart: `containerguard`, #262), a shared box uid stopping another box's helpers, and a run that deletes its sweep record, are decided residuals (#262); a filter driver written late no longer runs in a checkout, but can in git a trusted run starts later (B2-E1, #238); a private repository whose box has no token can no longer be asked, so its claims are refused | `remoteref_test.go` (a planted `commondir`, a global `insteadOf` and `GIT_DIR`, an `ext::` URL), `boot/remote_test.go` (a planted `remote.origin.url`, `insteadOf` and `commondir` before boot pin the operator's URL or nothing), `daemon/remoteclaim_test.go` (rewritten refs; origin re-pointed after boot; `TestARunBuildsTheCommitItsClaimWasCheckedFor`), `cli/mcpclaim_test.go` (the same on MCP), `watch/remoterefs_test.go`, `pipelinefile/checkout_test.go`, `publish/tip_test.go`, `cli/signing_test.go` (doctor), `gitguard/redirect_test.go` (real git, each plant): each was red before | L/Low · I/High | L/Low · I/High | **#220** |
| B2-T5 | Swap the box's `refs/notes/warden` while kiln verifies it, so a trusted skip, a republish or a tree-keyed reuse stands on a note object warden never accepted: the ref names a trusted note while warden reads it and the original object again when kiln re-reads the note id (A→B→A), so "the same id before and after" passes. Or, with no race, overwrite the loose file of the note A that the ref and the remote hold with the bytes of a trusted note B: git does not hash-check what it reads, so A reads as B | Fork / same-repo PR author, or a process a gate left behind (#237) | Every path verifies the exact note object it then acts on (`NoteVerifier.VerifyNote`: the object staged alone in a scratch repository that borrows the box's objects, re-hashed by `notes add -C` and refused unless its id is the one named, which must be a full object id; signed by a pinned key, for exactly that commit, full scope): the first publication and an accepted remote note (#206, #210); a trusted skip (`confirmSkip`) and the republish refusal (`proofRefusal`), #213; and a tree-keyed reuse's lent note (`lend`), #213. The box must still hold that object, and the remote hold it where publication is required. A lent proof's tree-scope checks (tree, fingerprint, runner, commit-scoped steps) judge that same object: the verify the loan rests on is pinned to it (`warden verify --note-object`, warden#449), warden reads that object once and checks its bytes against the id (git does not, so another trusted note's bytes planted under the pinned id would otherwise be judged; warden#455), and it must name the object back as `proven_note` with `proven_note_hash_verified: true` for the lent commit; a warden without the flag, or whose `--note-object` is not hash-verified, lends nothing (#239: `provenance/notepin_test.go`, and `tree_warden_test.go` against a real warden with the pinned note's loose object swapped for another trusted note's, red with the check removed). **Residual:** the scratch repository is made in the box user's temporary directory, where a process an untrusted run left behind can race it (#237; stopped before the guards compare on a macOS box with its own user); the structural fix is the VM. The source VSA attached at publish is warden's summary of the note the run stood on (`run.ProofNote`: the note a skip verified, or the one confirmed after the gate), attested in the same kind of scratch (after that object verifies there when keys are pinned; without them the summary is of an exact but unverified note, never reported trusted), naming only the run's checked ref and the pinned remote; warden's roster is `KILN_TRUSTED_KEYS` and its signer `KILN_WARDEN_SIGNER`/`KILN_WARDEN_SSH_KEY`, never a checkout's `.warden.yaml`: the scratch's `.warden.yaml` is always kiln's, written over anything placed there (a link is removed, never followed); an SSH key warden cannot use (it falls back to its own key without a word) is refused at start and by doctor, and a summary whose DSSE keyid is not that key's fingerprint fails the publish (`ports.ErrSummarySigner`); the staged note is recorded as `run.SourceNote` (the comparison with `ProofNote` guards against a faulty adapter; the staging and re-hash are what bind the object). A tree-keyed reuse, and an event not routed to prove, attach none (#242) | `engine/sourcevsa_test.go` (real git: the box's ref moved to another trusted note when publish starts, for a skip and a gate; red before), `provenance/sourcevsa_test.go` (the summary is of the note asked for and names the run's ref and the pinned remote; with keys pinned, unsigned, substituted or prefix ids are never attested; the box's SSH signer reaches warden; a summary by another key, or with the key unusable, is refused; a `.warden.yaml` file or link planted in the scratch names warden nothing), `engine/sourcevsa_test.go` `TestASummaryByAnotherKeyThanTheBoxsFailsThePublish`, `envconfig/wardensigner_test.go`, `sshkey/sshkey_test.go`, `cli/doctorsigner_test.go`, `engine/bindnote_test.go` `TestARepublishVerifiesTheExactNoteItPushes`, `TestASkipVerifiesTheExactNoteItStandsOn` (real git; the ref moves to a signed note for the verify and back), `republish_test.go` `TestARepublishRefusesWhenTheExactNoteDoesNotVerify`, `treekey_test.go` `TestATreeReuseVerifiesTheExactNoteItStandsOn`, `TestATreeReuseIsJudgedOnTheNoteItLends` and `equivalent_test.go` `TestAMergeResultLoanIsJudgedOnTheNoteItLends` (the ref names a matching note only during the verify; #239), `provenance/notepin_test.go` (the pin is sent, must be named back, a malformed pin or a warden without `--note-object` lends nothing), `provenance/substitute_test.go` (real git: B's loose object planted under A's id; an id that is not a full object id): each red against the code before #213 and #240 | L/Low · I/High | L/Low · I/High | **#213**; tree scope: **#239**; scratch race: #237; VSA: **#242**; object substitution in builds: **#241** (fixed by #259: the checkout's own store and kiln's `gitobj` reads are hash-verified, B2-T4); residual: warden's and goreleaser's reads of the clone |
| B2-T6 | Pass another commit off as an attested merge result (#208): a pull request author crafts a merge of its head with a branch posing as main, swaps the parents, plants a `refs/warden/merge/*` ref or a note, or plants a replace ref in the clone so another merge reads as M′, to have the operator's merge-result proof stand for a commit nobody gated | Fork / same-repo PR author, or a process a gate left behind | Opt-in per box (`KILN_PROOF_KEY=equivalent`), never for a fork. warden lends a proof only under the box's pinned keys (never the checkout's roster) for a full, local, undrifted run with the same tree and ordered parents, a base on the default branch's first-parent line, and no commit-scoped step in the commit's or the base's configuration (warden ADR 0012). kiln checks again itself: the same tree and the same two parents in order, and a base parent on the first-parent line of the watched branch as the pinned remote names it now (#220), each commit object hashed by kiln itself (`gitobj`, #241: `cat-file --batch` supplies the bytes, kiln checks them against the id, so a substituted object is refused and a forge-signed merge reads like any other). The lent proof rests on one note object, as for B2-T5. Any refusal runs the gate warden judges the loan against the watched branch's tip as the pinned remote names it, passed as `--trusted-anchor` and echoed back from the caller, never the clone's `origin/HEAD` (#269, warden#460/#465); a warden that cannot be pinned lends nothing. | `provenance/equivalent_test.go` (real git: swapped parents, another tree, one parent, a crafted base, a base main reaches only through a second parent, a replace ref, an unreachable remote, a signed merge where git shows signatures; every warden refusal and a warden too old proves), `provenance/equivalent_warden_test.go` (a real warden with #448: M′ lent to the forge's M; excluded, unpinned, swapped and crafted-base refused), `engine/equivalent_test.go` (kiln's own check overrides warden; the exact note, the remote's copy and a note changed during verify) | L/Low · I/High | L/Low · I/High | Residual: an opaque step that reads the commit's metadata and is not declared `commit_scoped:` is lent from M′ to M (warden ADR 0012 §4); object substitution in the clone: **#241** (fixed by #259: kiln's own merge, parent and first-parent reads are hash-verified); residual: warden's and goreleaser's reads of the clone |
| B2-T7 | Make the tree key lend a same-tree proof made under a weaker policy, by shrinking the push diff warden resolves the policy from (#276): on a polling box the watched tip is the commit itself, so a push base of the merge base with it measured an empty diff; or, while kiln read the "last tip seen" from the run ledger (`.kiln/state.json`, in the clone, writable by any run on the box's uid), forge it to name a commit close to the push | Same-repo PR author, or a process a gate left behind | Opt-in per box (`KILN_PROOF_KEY=tree`), never for a fork. The push base (`--push-base`, warden#465) is the push's before as the forge recorded it (GitHub repository activity, read with kiln's token: #279, page by page to the ref's latest 1000 changes, following only next pages on the API kiln was configured with: #282; the ledger is no longer read for it), else where the commit's history parts from it or from the watched branch, else the commit's first parent, and must lie strictly below the commit on its verified first-parent line (`gitobj.FirstParents`): a before off the line (a force-push, a merge's other parent) falls through and the measured diff always holds the commit's own change. A larger diff than the operator's gate measured only refuses (`provenance/basis.go` `pushBaseOf`) | `provenance/basis_test.go` (single- and multi-commit push, new branch, force-pushes, a hint naming a merge's other parent, above the commit, or no commit); `provenance/pushbase_warden_test.go` (real warden: a tip whose own change touches a risky path is refused the low-risk proof of its tree; red on the old base); `engine/treekey_test.go` `TestTheTreeKeyIsGivenTheForgesBeforeOfThePush` (a ledger naming another tip is not read); `github/activity_test.go` (pages followed, the cap, a next page off the API refused); `engine/pushbase_log_test.go` (each fallback said at Info) | L/Low · I/Med | L/Low · I/Med | Residual: where the forge cannot be asked (no token, a forge other than GitHub, an error, a push older than its ref's latest 1000 changes), a push of several commits is measured from history, as near as the commit's first parent, so the earlier commits' changes count only if the last one repeats them; the commit's own change always counts. No run on the box can choose that, and the run says it at Info, with why (#282). |
| B2-E2 | Docker socket from a gate: root on Linux; retag a local image another box is about to push | Fork PR author | **Partial.** A fork's run needs a maintainer's approval of its head (#149); service containers run without privilege gain (#133); and a trusted run does not start while a detached container on the box's pinned engine can write the clone, the git configuration, `PATH` or kiln's records, or reaches the host past its mounts (`containerguard`, #262). **Not covered:** what a gate does through the socket while it runs (root on Linux; retagging a local image another box is about to push), and on Linux a container is outside the run's Landlock domain: `connect(2)` to an existing socket is not a filesystem access Landlock governs | `containerguard` tests (a container that can write what a trusted run reads keeps it out); the socket abuse itself: none | L/Med · I/High (**partial; exploit untested**) | L/Med · I/High (**partial**) | **#262** (open) |
| B2-E3 | Fork's warden note used to skip the gate | Fork PR author | Fork never consults the note (`provenance.go:65`); no pinned keys = no skip (`provenance.go:68`); `--require-signed --key` (`provenance.go:80-84`) | `provenance_test.go:50,64,81` | L/Low · I/High | L/Low · I/High | — (but B2-I2 can steal the warden key) |
| B2-E4 | Fork publishes or opens a PR | Fork PR author | Policy `Publish=false` (`engine.go:415-419`); `Propose` refuses without secrets (`task/propose.go:26-33`) | `isolation_test.go:7`, `propose_test.go:183`, `daemon_test.go:402` | L/Low · I/High | L/Low · I/High | — |
| B2-D1 | Gate burns the box: fork bomb, disk, a hang | Fork PR author | `KILN_PHASE_TIMEOUT` (`engine.go:222-238`); load gate (ADR 0003); `--pids-limit` on services only (#133); gates run at Standard QoS since #212; the load gate and slots, not QoS, bound the box | `oversubscribed_test.go:60,91` | L/Med · I/Low (availability) | L/Med · I/Med | **Accepted residual** (availability): phase timeout and load gate bound it; Landlock limits files, not CPU, memory or processes (#140 admission, fixed by #149, makes it need an approved head). A gate whose output names a host failure (disk full, the container runtime read-only, docker unreachable) is inconclusive and retried on the hourly backoff (#298); a commit can print such a line itself, which buys it at most `EnvironmentRetryLimit` (6) hourly retries before the daily one, never a pass. The ledger and the check name only a fixed cause, never the line (#56) |
| B2-D2 | Delay or deny another box's builds through the shared build slots (ADR 0017 change 2): hold slots or keep places it took itself, take a slot's name first, squat a slot or place name another box would use next as a link, a FIFO or a directory, or plant its own places with a hash it computed or a `due` date it chose, which moves it in line | Another box's untrusted run (a `_kiln` member) | The shared slot directory is root's, group `_kiln`, sticky 3770, with a root-owned sticky `queue`; kiln opens every name there without following a link (`O_NOFOLLOW`), uses only a regular file with one link, and writes, truncates, dates or changes the mode of one only through that descriptor and only when its own uid or root owns it, so no box can make another's kiln write or read anything but its own entries (#284). The install script never follows, chmods, chowns or moves onto a name in it: the `queue`, `.seq`, `.turn` and `.salt` are its own temporary entries renamed over the names, what stood there goes to a root-only quarantine, and each name is checked after (#290, #294). Shared holder records and places name no repository, command or pull request; place names hash the repository and ref with a per-machine salt (`.salt`, root's, 0640, group `_kiln`), which hides them from non-members only: every `_kiln` member reads it (#288, #290). **Residual (accepted):** order and timing only, never integrity: a squatted name is refused (the other box waits for another slot or is refused its place), a forged place moves its own box in line | `lock/shared_links_test.go` (a symlink and a hard link planted under every name kiln writes, a FIFO, another box user's slot, turn and queue directory; red before), `lock/salt_test.go`, `cli/boxuser_salt_test.go` (the root script's queue section run against a symlink in its window, a symlink at the old aside name, a file at `queue`, a box winning the last rename, a hard-linked `.salt`; red before) | L/Med · I/Low (availability) | L/Med · I/Low (availability) | Accepted; #288 (repository names visible to other `_kiln` members: open question) |
| B2-E5 | Approval-free execution: every open fork PR is proved by default | Fork PR author | `watch.forks` defaults to `approved` (ADR 0006): a fork's pull request is built only once an `APPROVED` review on exactly its head exists from an `OWNER`, `MEMBER` or `COLLABORATOR`; a new push needs a new approval. No token, an API error or a forge without the check admits nothing. `all` restores the old behaviour and `kiln doctor` warns. Approval admits, it does not trust: an approved fork still runs as a fork (#149) | `watch/forkapproval_test.go`, `github/approval_test.go`, `config/config_test.go` (red before) | L/Low · I/High (a maintainer approves the head that runs) | L/Low · I/High | #140 (fixed by #149) |
| B2-E6 | Plant a `git`, `cosign`, `docker`, `warden`, `go` (or anything a trusted run's tools start) in a `PATH` directory the box user can write that precedes the real one (`~/.local/bin`, `~/bin`, `~/.cargo/bin`, `~/Developer/go/bin`, a Homebrew prefix); the next trusted run executes it **with secrets**. The git guard (B2-E1) covers configuration, not binaries | Fork PR author | kiln resolves the binaries it starts to absolute paths at boot (`execx.Resolve`). Every run without secrets records each entry of every user-writable `PATH` directory (owned by or writable by the box user, or under a directory that is) and every user-writable resolved tool: inode, size, mtime and the ctime the user cannot set, following symlinks. A run that planted or changed one fails, and its record stays. For a run whose head is untrusted (a fork, `--fork`, a pull request whose fork status is unknown) the record also stays after a clean finish, so a plant by a process the gate left behind is seen; a same-repo pull request's is cleared, since its author can push anyway. Boot, trusted and scheduled runs refuse while any box's record shows a new or different entry, until the operator runs `kiln box ack-tools` (named in the refusal; it takes a new baseline for a fork record). On Linux, Landlock keeps the gate off those directories. **Residual:** a process a same-repo pull request's gate leaves behind (escaping the process group) and that plants after its run finished is not seen; that author could push the same change anyway (`infrastructure/toolguard`, engine `guarded`, boot, `cli/acktools.go`). **Relinks and local runs (#173, [ADR 0007](adr/0007-a-relinked-tool-is-not-a-planted-one.md), proposed):** a re-created symlink that resolves to the same path, where the file has the same device, inode, size, mtime and ctime, passes as a relink and is logged; a changed resolved path or file still refuses. A relink needs a non-zero inode and ctime on both sides, so the portable fallback always refuses. The refusal names every record behind it: directory, start, finish, and whether each change came during the run or after it. **Evidence (#179):** each record names the run that took it and how it ended (a fixed label, inconclusive gates included), and records a comparison at the end that failed, so a record never observed to its end, one whose end could not be compared, and a legacy one are told apart; all three still refuse. `kiln box tools-report` (MCP `kiln_tools_report`) reads them without writing: the refused paths and whether each recorded file is still as recorded, never who changed it; recovery without acknowledging is through a clean signing runner (operating.md) (`toolguard/evidence_test.go`, `cli/toolsreport_test.go`, engine `toolevidence_test.go`). **Archive (#314):** `ack-tools` keeps each record it replaces or removes, byte for byte, in `acknowledged/` beside the records, under the record's lock, before replacing it; if it cannot, it replaces nothing. Nothing that decides a refusal reads the archive (the records are the state directory's own `*.json`), so it neither widens nor narrows what is trusted; it is as writable by the box user as the records (`toolguard/archive_test.go`, `cli/toolsreport_ack_test.go`). Runs outside a box still record host-wide from the moment they start (a draft that kept them local until they finished failed open). **Residual (relink):** a link swapped after a trusted run's check and swapped back before the next is not seen afterwards. This is the same check-to-exec window as a binary planted under a new name and removed again, which was already unseen. **Residual (limits):** only the file a link resolves to is fingerprinted, not sibling executables or libraries it loads from outside the watched directories (for example `codex-exec-server` next to `codex`). The records in `~/Library/Caches/kiln/toolguard` are writable by the box user, so a gate can rewrite or delete them. Only confinement mitigates either: Landlock on Linux, the Lima VM on macOS. **Vendor updates (#224, [ADR 0014](adr/0014-a-vendor-signed-update-is-not-a-planted-tool.md), proposed):** on macOS each entry's record names the Developer ID team and identifier its file's code directory names (read natively, not verified). A changed binary passes as a vendor update only if all of these hold. Its team is in the operator's `KILN_TOOLGUARD_VENDOR_TEAMS` (empty by default: blocks as before). The file is opened once (`O_NONBLOCK|O_NOFOLLOW`) and its `fstat` matches the fingerprint. From that descriptor every code page and sealed blob (including launch constraints) of the one slice of the host's CPU type matches its code directories, which name the same team and identifier with the hardened runtime. A universal binary with two slices of the host's CPU type (arm64 and arm64e) is refused, since the kernel picks its own. Page sizes are bounded to 4 to 64 KiB, and the check runs under its own deadline. An app bundle's sealed `CFBundleShortVersionString` is not lower. `/usr/bin/codesign --verify --strict --check-notarization -a <exact arch>` passes against the Developer ID anchor, team, identifier, `notarized` and the cdhashes the guard read. Afterwards the descriptor and the path are unchanged. It is then logged, recorded with the verified signer and an `update` stamp (record writes give up on a held lock after 30 s and refuse), and listed by `kiln box ack-tools` and `kiln box status`. A box that does not trust the stamped team refuses it. **Residual (vendor updates):** a bare Mach-O is not held to a version, so a genuine, notarized, hardened older release or copy passes. A genuine binary relocated next to files its signature does not seal is not seen. A rewritten record or plist can widen what is admitted, but only to genuine notarized code of a trusted team | `cli/toolguard_test.go` (real git: a `git` planted in a user-writable `PATH` directory never runs in the next push run, red before; an install after a same-repo run doesn't stop trusted runs; `ack-tools` lets them start again), `toolguard_test.go`, `engine/toolguard_test.go`, `execx/resolve_test.go`, `relink_test.go` and `scope_test.go` (#173: every bypass in ADR 0007's table; a run outside a box blocks mid-run and after a kill), `cli/toolguard_test.go` (a fork run outside a box records host-wide), `vendorupdate_test.go`, `signature_test.go` and `fifo_unix_test.go` (#224: every attempt in ADR 0014's table on fixtures in codesign's format, with only codesign faked; the real codesign against `/usr/bin/true`, an ad-hoc copy and a genuine Developer ID binary, thin and universal), `cli/vendorteams_test.go` | L/Med · I/High on macOS | L/Low · I/High | **[#167](https://github.com/klarlabs-studio/kiln/issues/167)**. Structural fix: untrusted builds in a disposable Lima VM, the host signing only the digest the VM produced (owner decision 2026-12-11), which removes the shared uid |

**Reproduction of B2-E1** (git 2.54.0, plain git, no kiln. Kiln's worktree
call is the same `worktree add --detach --force`):

```sh
git init -q -b main clone && cd clone && git commit -q --allow-empty -m one
git worktree add -q --detach --force ../forkwt HEAD          # the fork gate's worktree
cd ../forkwt && C=$(git rev-parse --git-common-dir)          # -> clone/.git
printf '#!/bin/sh\necho "HOOK RAN with SECRET=$SECRET" > /tmp/pwned\n' > "$C/hooks/post-checkout"
chmod +x "$C/hooks/post-checkout"; cd ../clone && git worktree remove --force ../forkwt
SECRET=registry-password git worktree add -q --detach --force ../pushwt HEAD   # the next push run
cat /tmp/pwned   # HOOK RAN with SECRET=registry-password
```

### B3 kilnd / MCP caller → engine

| ID | Threat | Actor | Control | Test | Residual S | Residual M | Follow-up |
|---|---|---|---|---|---|---|---|
| B3-S1 | Unauthenticated API use | Internet | No boot without a token (`daemon.go:76-79`); bearer on every non-probe route, constant time (`daemon.go:98-100,141-150`) | `daemon_test.go:108,146,168` | L/Low · I/High | L/Low · I/High | — |
| B3-E1 | **Token holder claims push/tag for any commit** (the v0.1.0 bug) | Token holder | Claim checked against the clone: push = contained in the branch, tag = peels to the SHA (`internal/boot/claim.go:45-94`, called by kilnd at `daemon.go:208`; #130, shared since #147) | `eventclaim_test.go:16` | L/Low · I/High | L/Med · I/High | residual below |
| B3-E2 | Push claim for an **old ancestor** of the branch: rebuild a vulnerable commit, move `:latest` back | Token holder | A push claim must be the branch's tip, remote-tracking or local, not an ancestor: 403 otherwise (`boot.CheckClaim`, #151); `:latest` and version tags move only for the tip, so a local `kiln run --event push --sha <old>` keeps only its `sha-` tag (#158) | `daemon/pushauthority_test.go` `TestRunPushClaimForAnOldAncestorIsRefused`, `publish/tip_test.go` `TestLatestMovesOnlyForTheBranchTip` (each red before) | L/Low · I/Med | L/Low · I/Med | #144 (fixed by #151, #158) |
| B3-E4 | **Push or tag claimed as a fork**: isolation grants a push or tag secrets, publish and the skip whatever `fork` says, while the engine confirmed no note for a fork, so the run skipped on a ref-only verify and published with secrets | Token holder / injected agent (`fork: true` on kilnd `POST /v1/run`, MCP `kiln_run`), operator (`kiln run --fork`) | The engine refuses a push or tag with `fork` before anything runs (`engine.forkClaim`, Execute and Republish); every run granted a skip has its note confirmed (`expectsPublishedNote` keys on `policy.Skip`) | `engine/forkpush_test.go`, `daemon/forkpush_test.go` (red before: the fork push succeeded) | L/Low · I/High | L/Low · I/High | review of #240 |
| B3-E3 | **MCP `kiln_run` push/tag for any commit**, including a fork head parked in the clone, through a prompt-injected agent | Token holder / injected agent | Opt-in `KILN_MCP_ALLOW_RUN` (`mcpsrv.go:208`), then the same claim check as kilnd (`boot.CheckClaim`, called at `cli/mcp.go:183-186`; the checked ref is what the run records, `:202`). `kiln run` on the CLI stays unchecked: its caller is the operator at the box. | `mcpclaim_test.go:18`, `mcpsrv_test.go:93` | L/Low · I/High | L/Low · I/High | #143, fixed by #147; old ancestors remain (#144) |
| B3-T1 | Caller's `pr` contradicts its `ref` | Token holder | Refused (`daemon.go:215-222`) | `runtrust_test.go:35` | L/Low · I/Low | L/Low · I/Low | — |
| B3-D1 | Pin the box with stacked synchronous runs | Token holder | One `/v1/run` at a time, 429 otherwise (`daemon.go:228-234`, #129); 4 MiB body cap (`daemon.go:45,458-467`); read and header timeouts (`cmd/kilnd/main.go:57-67`). Webhook builds are unbounded goroutines waiting on the lock for up to 60 min (`daemon.go:321-338`). | `runtrust_test.go:48`, `daemon_test.go:440` | L/Low · I/Low | L/Med · I/Low | #135 (MCP lock + slot) |
| B3-I1 | Run records and output leak | Token holder | Behind the bearer; `readyz` reveals the clone path unauthenticated (`daemon.go:161-174`), accepted as low on loopback | `daemon_test.go:120` | L/Low · I/Low | L/Low · I/Low | — |
| B3-R1 | Who triggered a run is not recorded | Token holder | One shared token, no caller identity in the ledger | none | L/Med · I/Low | L/High · I/Med | **Accepted residual** for single-operator use; multi-org needs per-caller tokens (not filed: a feature, not a gap in a claimed control) |

### B4 Box → registry

| ID | Threat | Actor | Control | Test | Residual S | Residual M | Follow-up |
|---|---|---|---|---|---|---|---|
| B4-T1 | Unsigned artifact pushed | — | cosign preflight before any push (`publish.go:104-116`); goreleaser config without `signs:` refused (`goreleaser.go:210-215`) | `publish_test.go:183`, `goreleaser_test.go:216` | L/Low · I/Med | L/Low · I/Med | — |
| B4-S1 | Source verdict for one commit attached to another's build | — | Producer join (`publish.go:325-331`); consumer join (`verify.go:533-560`) | `publish_test.go:689`, `verify/policy_test.go:125` | L/Low · I/High | L/Low · I/High | — |
| B4-T2 | Uncommitted operator edits in the image | — | Fresh worktree per phase (`worktree.go:120`) | worktree tests | L/Low · I/Med | L/Low · I/Med | — |
| B4-T3 | Signed artifact built from attacker-influenced inputs (B2-E1, B2-T1, B2-T2, B2-E2) | Fork PR author | See B2 | — | L/Low (via B2) | L/Low (via B2) | #141 (fixed by #165), #142 (fixed by #152, #157) |
| B4-I1 | Signing key material in logs, the ledger or a check | — | PEM value refused at startup (`cosignkey.go:43`); argv redaction (`execx.go:75-83`); ledger, prove and publish checks and proof-key reasons keep each command's `Summary()` only, never its output (`run.WithoutOutput`, #307) | `cosignkey_test.go:18,74`; `summary_leak_test.go`, `reasonleak_test.go`, `withoutoutput_test.go` | L/Low · I/High | L/Low · I/High | #136 (secret IDs in the predicate) |
| B4-E1 | A compromised dependency or base image in a **trusted** build steals registry or cosign credentials | Compromised dependency | Push builds hold secrets by design (`isolation.go`); service images are pinned by digest (#133); the App token a release holds is scoped to the box's repository and kiln's permissions (#155) | none | L/Low · I/High | L/Med · I/High | #133; #146 (fixed by #155) limits the token's blast radius |
| B4-E2 | Installation token from one repository's release writes to every repository in the installation | Compromised dependency | The mint names exactly the box's repository and kiln's permissions (`checks`, `statuses`, `contents`, `pull_requests`: write; `metadata`: read), the same set the `kiln app create` manifest asks for; with no repository to scope to, kiln mints nothing (#155) | `github/appscope_test.go` `TestAppTokensAreScopedToTheBoxRepository`, `TestAppTokensRefuseToMintWithoutARepository` (red before) | L/Low · I/Med | L/Low · I/Med | #146 (fixed by #155) |

### B5 Box → rollopsd admission

| ID | Threat | Actor | Control | Test | Residual S | Residual M | Follow-up |
|---|---|---|---|---|---|---|---|
| B5-S1 | Artifact signed by the wrong key or identity | — | Policy requires a key or identity+issuer pair (`policy.go:129-162`), fails closed on unknown fields (`policy.go:115`) | `policy` tests | L/Low · I/High | L/Low · I/High | — |
| B5-S2 | Artifact from a commit warden never gated | — | `source.required` + pinned gate keys (`policy.go:85-100,164-167`); commit join | `verify/policy_test.go:108,125`; `examples/chain/chain.sh` | L/Low · I/High | L/Low · I/High | — |
| B5-E1 | **Feature-branch, rebuilt-old or other-repository artifact registered as a release**: nothing in the policy pins ref or repository | Repo writer / token holder | A verification policy can pin `source.repository` and `source.refs`, read from the signed provenance; an unlisted ref, another repository, or provenance naming no ref when refs are required fails, and `Checks()` says when a policy pins no ref (#154). Push authority is tip-only (#151, #153, #158) | `policy/policy_test.go`, `verify/origin_test.go`, `cli/verifyorigin_test.go` | L/Low · I/High with `source` pinned; L/Med · I/High for a policy that pins none | L/Low · I/High with `source` pinned | #145 (fixed by #154, with #144) |
| B5-S3 | Artifact key rotation or private Rekor breaks admission | — | Keys list, trusted root (ADR 0001); RollOps side open (ADR 0002 finding 1) | `rotation_test.go:53` | L/Low · I/Low | L/Low · I/Med | RollOps-side |

### B6 Operator → box

| ID | Threat | Actor | Control | Test | Residual S | Residual M | Follow-up |
|---|---|---|---|---|---|---|---|
| B6-I1 | Secrets written into the launchd plist or systemd unit | — | Allowlist of *references* (`boxenv.go:27-50`); non-empty `COSIGN_PASSWORD` withheld (`box.go:184`); unit `0600` (`box.go:160,165`) | `boxenv_test.go` | L/Low · I/High | L/Low · I/High | — |
| B6-S1 | App-manifest redirect hijacked: another page's code exchanged, or a DNS-rebinding page reaches the listener | Local web page | Loopback listener (`app.go:82`); Host check (`app.go:186-189`); 256-bit state, constant time (`app.go:154-160,242`); single use (`app.go:249-253`); code shape (`manifest.go:132,138`) | `app_test.go:127,182,211` | L/Low · I/High | L/Low · I/High | #119 (real round trip before release) |
| B6-I2 | App key leaked at creation | — | `O_EXCL` + `0600` + explicit chmod (`app.go:274-282`); key never formatted (`manifest.go:119-128`) | `app_test.go:127` | L/Low · I/High | L/Low · I/High | — |
| B6-I3 | Kiln token at rest | — | macOS keychain with a binary ACL (`credstore.go`); `0600` file elsewhere. The keychain tools run by fixed path, `/usr/bin/security` and `/usr/bin/secret-tool`, never from `PATH`, whose user-writable directories come first: a planted `security` would otherwise be handed the token (#230, the class of B2-E6). A Linux box without `/usr/bin/secret-tool` uses the file | `credstore_test.go`, `pinned_test.go` (a PATH lookup or a bare tool name fails the test), `boot/stored_token_test.go` | L/Low · I/Med | L/Low · I/Med | file fallback readable by B2 (#140) |
| B6-T1 | Proposal force-pushes a source-of-truth branch | Malicious `.kiln.yaml` | `kiln/` namespace at load (`config.go:650-671`) and at push (`propose.go:35-42`, `write.go:23-35`); empty base = watched ref (#120) | `write_test.go:5,13,21`, `config_test.go:553`, `propose_test.go:267,291` | L/Low · I/High | L/Low · I/High | — |
| B6-E1 | A scheduled scan holds write credentials | Malicious `.kiln.yaml` | Secrets only for the proposing task; `KILN_EVENT=schedule` (`engine.go:632-640`, #128) | `scheduled_test.go:59,90,99` | L/Low · I/Med | L/Low · I/Med | — |

### B7 Kiln repository → GitHub release consumers

| ID | Threat | Actor | Control | Test | Residual S | Residual M | Follow-up |
|---|---|---|---|---|---|---|---|
| B7-S1 / B7-E1 | Spoof kiln's release identity or elevate branch push access into signing and publishing authority | Repo writer | Only pushes of `v*` tags trigger the workflow (`.github/workflows/release.yml:9-11`). Workflow defaults grant no permissions, and only the release job receives `id-token: write` and `contents: write` (`:20,27-31,42-49`). GoReleaser runs its normal release validation (`:88-89`) and checks that the selected tag points at HEAD ([GoReleaser v2.19.0](https://github.com/goreleaser/goreleaser/blob/v2.19.0/internal/pipe/git/git.go#L178-L198)). Consumer verification pins the exact workflow, `@refs/tags/$VERSION` and GitHub's OIDC issuer (`SECURITY.md:41-46`). Release tag push access remains trusted. | `internal/arch/release_test.go:13` (workflow configuration). Untested in this repo for GoReleaser's tag check and live verification of the identity pin. | L/Low · I/High | L/Low · I/High | — |

## 5. Gaps

### Filed by this model (label `security`, ordered by risk)

Each issue is self-contained, with an attack path, a fix plan and a test that
is red before the fix.

| Rank | Issue | Boundary | One line |
|---|---|---|---|
| 1 | ~~#140~~ | B2 | Every open fork PR runs on the box as the operator's user, with no approval step. **Fixed by #149**: a fork runs only once a maintainer approves its head (ADR 0006). |
| 2 | ~~#141~~ | B2 | A fork gate can plant git hooks or config in the box clone that the next trusted run executes with secrets (reproduced). **Fixed by #165** (with #150, #244, #234). |
| 3 | ~~#142~~ | B2 | Untrusted gates write the Go build cache and hard-linked dependency dirs that signed builds read. **Fixed by #152, #157**. |
| 4 | ~~#143~~ | B3 | MCP `kiln_run` push/tag claims are not checked (the #130 bug class on MCP). **Fixed by #147**: one `boot.CheckClaim` for kilnd and MCP. |
| 5 | ~~#144~~ | B1/B3 | Push authority reaches any branch, any repository's delivery and any old ancestor; `:latest` follows it. **Fixed by #151, #153, #158**. |
| 6 | ~~#145~~ | B5 | A verification policy cannot pin the source ref or repository. **Fixed by #154**. |
| 7 | ~~#146~~ | B4 | App installation tokens are minted for every repository and permission of the installation. **Fixed by #155**. |
| 8 | ~~#167~~ | B2 | A fork gate can plant a binary in a user-writable `PATH` directory ahead of `/usr/bin` that the next trusted run executes (macOS). Fixed: binaries pinned at boot, `PATH` watched, trusted runs refuse on a change; the Lima VM is the structural fix. **Fixed by #168**. |

### Already tracked by the #66 splits (not duplicated here)

| Audit item | Where | Relation to this model |
|---|---|---|
| H2: commit-sourced `.kiln.yaml` (split 4) | #131 | Actor "malicious `.kiln.yaml`"; ADR 0005 must extend B2 when the file comes from the commit |
| M5: Landlock for fork prove and tasks (split 7) | this PR | Containment for B2-I2 on Linux, for every run without secrets (fork and same-repo PRs): setup, gate, nox and tasks. `.git` (but the worktree's own index) and the trusted `GOCACHE` are read-only or closed; runs without secrets get copies, not hard links (#142). Doesn't cover macOS boxes, the docker socket (B2-E2) or resource exhaustion (B2-D1). `KILN_CONFINE=required` refuses to run unconfined. |
| M8 + L9: secret IDs in the predicate; `kiln status` shows kept files | #136 (and #126) | B4-I1 / repudiation of what a build consumed |
| L1: SECURITY.md verify identity | #137 (and #124) | B5: consumers verify the right workflow identity |
| H3 structural: authority from evidence (split 5) | #147, and the arch test in this PR | kilnd and MCP share one claim check (`boot.CheckClaim`, #147). `internal/arch/claims_test.go` fails when a path from a remote surface reaches the engine without it, and when a new file calls the engine without being classified remote or local |
| M4: credential-file paths and DSNs scrubbed (split 6a) | #132 | B2-I1 |
| M6: service containers without privilege gain (split 6b) | #133 | B2-E2, B2-D1 (services only) |
| M2: `Run.Clone` copies tasks | #134 | Ledger integrity |
| M9: MCP `kiln_run` takes the lock and a slot | #135 | B3-D1 |

### The top five risks

1. **Fork PR code runs as the box user, by default** (B2-E5, B2-I2; #140).
   On a public repository, anyone who opens a PR reaches every on-disk
   credential the box holds. The isolation matrix is correct, but it only
   governs environment variables. While the box user is the operator, that
   includes the operator's cloud and cluster credentials (B2-I3, #227):
   ADR 0015 moves boxes to their own user, which removes those, not the
   box's own (ADR 0012 S3).
   **Status:** fixed by #149 (a fork runs only once a maintainer approves its
   head). ADR 0015 and 0017 (a user per box) are in `main`, but no box has
   moved yet, so the operator's credentials stay reachable until they do.
2. **Fork to trusted escalation through the shared `.git` or `PATH`** (B2-E1; #141, now fixed: hooks off, config watched and restored, trusted runs refuse on a pending change. B2-E6; #167, now fixed: binaries pinned at boot, user-writable `PATH` directories watched, trusted runs refuse on a planted binary).
   Reproduced with plain git. It turns a no-secrets gate into code that runs
   inside the next publishing run.
   **Status:** fixed, as above. What a run leaves outside its process group
   can still write later on a macOS box running as the operator (#237): open
   until boxes move to their own users.
3. **Poisoned inputs to signed builds** (B2-T1, B2-T2; #142). The Go cache is
   shared with goreleaser across trust levels and boxes. Same-repo PRs write
   through hard links.
   **Status:** fixed by #152 (an untrusted cache trusted builds never read;
   copies, not hard links, for runs without secrets) and #157 (a cache per
   box). Caches scoped by trust beyond Go are #195 (open, design).
4. **Push authority wider than the reviewed tip** (B1-E1, B1-S2, B3-E2,
   B5-E1; #144, #145). A feature branch, a replayed or foreign delivery, or an
   old ancestor yields a fully verifying artifact and moves `:latest`, and the
   policy can't tell it apart from a release.
   **Status:** fixed by #151, #153 and #158 (push authority is the watched
   branch's tip; `:latest` moves only for it) and #154 (a policy can pin the
   source repository and refs; a policy that pins none still verifies any
   ref, and says so).
5. **Trusted-build credentials with a wide blast radius** (B4-E1, B4-E2;
   #146). A compromised dependency in one repository's tag release gets an
   installation token that can write to every repository the App is
   installed on.
   **Status:** fixed by #155 (tokens scoped to the box's repository and
   kiln's permissions).

   This replaces the original fifth risk, the #130 bug class on MCP (B3-E3,
   #143), which #147 fixed by giving kilnd and MCP one claim check,
   `boot.CheckClaim`.

### Status as of 2026-12-20: what stays open

Every ranked risk above and every #66 split is fixed. What is not:

| Item | Status |
|---|---|
| **B2-I3, #237, #262**: a box running as the operator | **Pending the fleet's move.** The code is in `main`: a box as its own user (ADR 0015), a user per box with shared build slots (ADR 0017: #283, #284, #286, #290, #294), and the process sweep and scheduled-job check (#258, #292, #294). The sweep is off for a login account, and every box still runs as the operator, so what an untrusted run leaves behind, the operator's credentials, and one uid shared by every box stay live until each box is reinstalled with `kiln box install --user auto`. |
| **B2-E2**: the docker socket from a gate | **Partial**, see its row. Admission (#149), service hardening (#133) and `containerguard` (#262) cover what a container left behind can do to a trusted run, not what a gate does through the socket while it runs; untested. |
| **B2-D1**: a gate exhausts the box | **Accepted residual** (availability). |
| **B3-R1**: who triggered a run | **Accepted residual** for single-operator use. |
| **B5-S3**: key rotation or private Rekor breaks admission | Open on the RollOps side (ADR 0002 finding 1). |
| **#272**: the signing key is age-encrypted to classic X25519 recipients | The code moved to post-quantum recipients (#277); the key's rotation is pending with the owner. |
| **#288**: repository names in the shared build line | Salted (#290), which hides them from users outside `_kiln` only: every box user reads the salt, so one box can confirm a repository it guesses for another's place. Open question. |
| **#204**: warden pushes notes with the operator's credentials | Install warns and doctor probes (#301); warden still pushes notes with the operator credentials where `status.enabled` is set, by design until warden can use a box credential. |
| **#195**: trust-scoped dependency and build caches beyond Go | Open; design. |
| **B2-D2**: the shared build slots between boxes (ADR 0017 change 2) | **Accepted residual**, see its row: a box can delay or deny another box's builds by holding slots, squatting a slot or place name, or forging its own places and `due` dates; order and timing only, never integrity. The #288 salt hides repository names from non-members of `_kiln` only. |

## 6. Assumptions (untested)

- Exploitation of the Go build cache (B2-T1): the sharing is a fact from the
  code and a test, but planting a cache entry that a release build links has
  not been demonstrated.
- B2-I3's control rests on the operator's home being closed (0700) to the
  box user, and on the box not using the operator's Docker Desktop. The
  migration script and `kiln doctor` run as the box user check the first on
  the machine; no test runs with a real second uid. The second is
  documented, not enforced.
- B2-I2 on macOS and B2-E2 follow from "same uid, no confinement" and haven't
  been run against a live box. On Linux, B2-I2's containment is tested against
  a real kernel in CI, not against a live box. B2-E1 has been reproduced.
- B2-E6 records the `PATH` of the box whose fork run it watches. A box of the
  same user whose `PATH` holds a user-writable directory the watched box's
  does not is not covered for that directory; `kiln box install` captures the
  installing shell's `PATH`, so boxes installed from one shell share it. A
  trusted run that is already running when another box's fork run plants is
  not stopped, the same window B2-E1 has. Both go away with the Lima VM.
- kilnd is fronted by TLS whenever it's reachable beyond loopback. Kiln itself
  serves plain HTTP.
- The box checkout's `.kiln.yaml` changes only through the operator or the
  reviewed watched branch.
- Warden's key store is readable by the box user. That's how warden signs on
  the box, and it puts the key inside B2-I2's reach.
- B1-S2 needs another repository's webhook to share this box's secret (an
  org-level hook or a reused secret).

## 7. Keeping this model true

- A PR that adds a **surface, flag, environment variable, credential or
  writable shared path** updates the boundary table it touches. A new row
  with no control and no issue blocks the merge.
- Any code path that turns a caller's input into `EventPush`/`EventTag`,
  `Fork=false` or `Policy.Secrets` needs a row in B1 or B3, plus a test that
  a false claim is refused. That rule would have caught the v0.1.0 bug and
  #143. Remote surfaces check claims through one function,
  `boot.CheckClaim` (`internal/boot/claim.go:45`); a new surface calls it
  rather than writing its own.
- Re-run the review at each minor release, and record the commit it was read
  against at the top of this file.

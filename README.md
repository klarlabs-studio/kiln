<p align="center">
  <img src="assets/logo.svg" alt="kiln" width="116" height="116">
</p>

<h1 align="center">kiln</h1>

<p align="center">
  <a href="https://github.com/klarlabs-studio/kiln/actions/workflows/ci.yml"><img src="https://github.com/klarlabs-studio/kiln/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/klarlabs-studio/kiln/releases/latest"><img src="https://img.shields.io/github/v/release/klarlabs-studio/kiln?sort=semver" alt="Release"></a>
  <a href="https://pkg.go.dev/go.klarlabs.de/kiln"><img src="https://pkg.go.dev/badge/go.klarlabs.de/kiln.svg" alt="Go Reference"></a>
  <a href="https://goreportcard.com/report/go.klarlabs.de/kiln"><img src="https://goreportcard.com/badge/go.klarlabs.de/kiln" alt="Go Report Card"></a>
  <a href="https://slsa.dev/spec/v1.0/levels"><img src="https://img.shields.io/badge/SLSA-v1%20provenance-f59e0b" alt="SLSA v1 provenance"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/klarlabs-studio/kiln" alt="License: Apache-2.0"></a>
</p>

**Warden proves a commit. Kiln turns that commit into a signed artifact. RollOps is the only thing allowed to ship it.**

Kiln is a signed-artifact factory. It is deliberately *not* a GitHub Actions clone, not a `runs-on` worker, and not a CD product. GitHub stays the forge — pull requests, Checks, GHCR. Kiln takes the compute and the build provenance.

```
developer
  → warden   (local gate + signed note on the commit)
      → kiln     (re-prove if needed, build, cosign, publish, Checks)
          → registry (image@sha256 + moving tag)
              → rollopsd (imagePolicy / plan / apply / verify / rollback)
```

| Piece | Job |
|---|---|
| **Warden** | Source gate. `.warden.yaml` is the only check language. Signed note on `refs/notes/warden`. |
| **Kiln** | Remote re-prove (unless a trusted note lets it skip), `docker` build/push, `cosign` sign, GitHub Checks. |
| **Nox** | Optional scanner Kiln may invoke. Not CI. |
| **RollOps** | CD. `imagePolicy`, plan, apply, drift-verify, rollback. Kiln never applies. |

> **Who checks the signature.** Kiln signs; something has to verify. RollOps
> does, and it is off until you configure it.
>
> Given a key and a builder policy, `rollopsd` enforces the chain before apply
> and fails closed: the cosign signature, then SLSA provenance from a builder
> you name, then the source gate — checking that the commit the gate vouched
> for is the commit the artifact was built from. Not the `verification:`
> setting, which is drift-detection depth (checksum stamp, live diff,
> auto-reconcile) and a different thing entirely.
>
> ```
> ROLLOPS_COSIGN_KEY=cosign.pub            # or _IDENTITY + _ISSUER for keyless
> ROLLOPS_PROVENANCE_BUILDERS=https://github.com/klarlabs-studio/kiln@
> ROLLOPS_SOURCE_GATES=https://warden.klarlabs.de
> ROLLOPS_SOURCE_KEYS=<warden key show>
> ```
>
> With none of it set no gate is wired at all, and RollOps deploys whatever Git
> points at — unsigned included. That is what was measured against a live
> cluster: an unsigned image deployed cleanly. It was a true measurement of an
> unconfigured daemon, and this note previously reported it as a missing
> capability, which it is not. The gap is a default, not an absence.
>
> Verifying somewhere else is still reasonable — `kiln verify --policy` in the
> step before you deploy, or at admission — and needs no kiln in the pipeline
> that built the artifact.

Status: OSS MVP, Apache-2.0, module `go.klarlabs.de/kiln`, Go 1.26.

---

## Start here: verify something

Before kiln builds anything for you, it can check what somebody else built.
This needs no build box, no repository and no account — kiln and cosign:

```bash
brew install --cask klarlabs-studio/tap/kiln && brew install cosign

curl -fsSLO https://github.com/klarlabs-studio/kiln/releases/latest/download/policy.github-actions.example.yaml
kiln verify --policy policy.github-actions.example.yaml \
  ghcr.io/actions/actions-runner@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300
```

```
  skip     signature    not required by the policy (signature.provenanceOnly): the provenance attestation's signer is checked instead
  ok       provenance   built from 8cfa104 on refs/heads/main
  ok       builder      https://github.com/actions/runner/.github/workflows/docker-publish.yml@refs/heads/main
  unknown  source gate  not checked: … carries no source verdict kiln can read; name the gate's keys in source.keys to require one …

chain verified, with unchecked links above
```

That is GitHub's own runner image, attested by GitHub Actions with
`actions/attest-build-provenance`, which signs a provenance attestation and no
image signature. The policy says whose signature the attestation must carry
and which builder is acceptable, and `provenanceOnly: true` says not to ask
for an image signature; without that line a missing one fails. Change the
identity and builder to your workflow and the same command gates your
deploys. Exit code `0` verified, `2` a
link broke. A kiln-built artifact adds the last line: the commit's gate
verdict, signed by the gate and carried on the image — see
[The provenance chain](#the-provenance-chain).

`scripts/e2e-verify-chain.sh` is the proof that this holds from a clean
machine: a container with only kiln and cosign verifies a kiln-built image ten
times out of ten and refuses an unsigned image, a moved tag and a wrong
builder, every time.

## Install

```bash
brew install --cask klarlabs-studio/tap/kiln   # macOS and Linux
```

```bash
go install go.klarlabs.de/kiln/cmd/kiln@latest
go install go.klarlabs.de/kiln/cmd/kilnd@latest   # optional HTTP surface
```

Or take the archive from [Releases](https://github.com/klarlabs-studio/kiln/releases) —
and verify it, since a tool that argues for verification and ships unverifiable
downloads is arguing against itself. Every release carries a cosign bundle over
the checksum manifest, signed keylessly by the release workflow, plus a
CycloneDX SBOM per archive:

```bash
VERSION=v0.4.1   # the release you downloaded

cosign verify-blob \
  --bundle checksums.txt.bundle \
  --certificate-identity \
    "https://github.com/klarlabs-studio/kiln/.github/workflows/release.yml@refs/tags/$VERSION" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  checksums.txt
sha256sum --check --ignore-missing checksums.txt
```

The identity is the point: the signature names the workflow and the tag that
produced the file, so it cannot be reused for a build made anywhere else.
That is also why `$VERSION` has to match the release you actually downloaded
— this command used to carry a hardcoded `v0.1.0`, so running it against any
later release failed with

```
failed to verify certificate identity: no matching CertificateIdentity found,
expected SAN value "...@refs/tags/v0.1.0", got "...@refs/tags/v0.4.1"
```

which reads exactly like a forged artifact and is nothing of the sort. An
instruction that makes a good release look tampered with costs more trust
than it buys.

Kiln shells out to tools that must already be on the box:

| Tool | Needed for |
|---|---|
| `git` | always |
| `warden` | always — a missing gate is a **prove failure**, never a skip |
| `docker` | publishing an image |
| `goreleaser` | publishing binaries |
| `cosign` | publishing anything — nothing leaves kiln unsigned |
| `nox` | only when `prove.nox: true` |

`kiln doctor` tells you which of these are missing before a build discovers it the hard way.

---

## Quick start

```bash
brew install --cask klarlabs-studio/tap/kiln klarlabs-studio/tap/warden
cd your-repo
warden init         # the gate: .warden.yaml with test and lint commands for this repository
kiln init           # .kiln.yaml from what is already in the repository (and /.kiln/ in .gitignore)
kiln doctor         # what is missing, before a build finds out
kiln login          # a GitHub token, stored in the OS keychain
kiln box install    # a schedule that ticks this repository every 5 minutes
```

**For an organisation, use a GitHub App** instead of a person's token. kiln
registers one in your organisation, with exactly the permissions it needs, from
your browser:

```bash
kiln app create --org your-org --key-file ~/.config/kiln/github-app.pem
```

It saves the App's private key to that file (0600, never printed), and prints
`KILN_GITHUB_APP_ID` and `KILN_GITHUB_APP_KEY_FILE` plus the link to install the
App on your repositories. Export both and run `kiln box install`. Every
organisation registers its own App; there is no shared one to install
([ADR 0004](docs/adr/0004-each-org-registers-its-own-github-app.md),
[operating](docs/operating.md#a-github-app-instead-of-a-token)).

Point it at a clone nothing else touches — a box in the tree you work in will
occasionally gate a commit your editor or another agent just moved out from
under it. Your machine is now the build box. It uses the toolchain you already have —
no runner image, no token in a cron line, no cluster. `kiln box uninstall`
removes it.

**Publishing an image** needs three more things on the box, and `kiln doctor`
checks each one:

```bash
cosign generate-key-pair                 # keep cosign.pub for whoever verifies
export KILN_COSIGN_KEY=$PWD/cosign.key   # or a KMS / k8s:// reference, see Signing
export COSIGN_PASSWORD=...               # empty for an unencrypted key; see Signing
docker login ghcr.io                     # whatever registry .kiln.yaml names
kiln doctor && kiln box install          # install from the same shell
```

`kiln box install` copies kiln's settings (`KILN_COSIGN_KEY`, the GitHub App,
`KILN_TRUSTED_KEYS`, `DOCKER_HOST`, …) from that shell into the schedule, and
lists them. It never copies a token or a non-empty `COSIGN_PASSWORD`: the unit
is a plain-text file. It pins `KUBECONFIG=/dev/null`, so no run falls back to
your `~/.kube/config` and its current context; a box that needs one cluster
(a `k8s://` signer) names a least-privilege file with `--kubeconfig`.

Two things a first run commonly hits, and the fix each error names:

- **"gate could not run … prove.setup"**: kiln gates a fresh worktree with
  nothing installed. `kiln init` writes `prove.setup` when it finds a lockfile;
  otherwise add one (`setup: npm ci`).
- **"no .warden.yaml"** from `kiln doctor`: without one the gate runs only
  warden's credential scan, and a green `Kiln / Prove` means no tests ran.

## In detail

```bash
cd your-repo

# 1. Validate. Runs no gate, builds nothing, pushes nothing.
kiln doctor

# 2. Build one commit.
kiln run --sha HEAD --event push --ref refs/heads/main

# 3. Or let it discover work. This is the cron shape.
kiln watch --once
```

A repository with no `.kiln.yaml` still works: Kiln proves every event and publishes nothing. That is the right behaviour for a library.

---

## Configuration

### `.warden.yaml` — the checks

Owned by Warden. Kiln shells out to `warden run pre-push --attest-only` and does not read this file. It has no opinion about what your checks are.

`--attest-only` is warden's CI mode: run the gate, write the provenance note, move no refs. The bare form is a git hook — it also pushes — and kiln never moves a branch.

### `.kiln.yaml` — publish and routing

```yaml
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove, publish]
prove:
  from: warden          # the only accepted value
  nox: false
publish:
  - kind: image                        # the image RollOps deploys
    image: ghcr.io/klarlabs-studio/kiln
    tags: [sha, latest]                # sha + at least one of latest|semver
    sign: cosign
    platforms: [linux/amd64]
    dockerfile: Dockerfile
    context: .
  - kind: binaries                     # the release a human downloads
    from: goreleaser                   # .goreleaser.yaml owns the mechanics
    on: [tag]
watch:
  remote: origin
  ref: main
  pull_requests: true
  tags: true              # false: tags are built by hand; the box log and kiln status name each waiting tag
  superseded_tags: false   # true also builds tags a newer release on their major line overtook
```

`publish:` is a **list**, because "signed artifact" is not a synonym for "container image": one proven commit routinely yields an image *and* a set of release binaries. A third kind later is one more list entry rather than one more top-level key.

Unknown fields are rejected. A `deploy:` or `apply:` key is a load error that names RollOps. `on.tag` inherits `on.push` when omitted.

See [`examples/pipeline.example.yaml`](examples/pipeline.example.yaml) for the Glossa-shaped version, and [`docs/configuration.md`](docs/configuration.md) for the full schema.

### Environment

| Variable | Role |
|---|---|
| `KILN_DB` | Run ledger path (default `.kiln/state.json`) |
| `KILN_DRY=1` | Plan tags; call neither docker nor cosign |
| `KILN_WARDEN` / `KILN_NOX` / `KILN_GORELEASER` | Binary names |
| `KILN_TRUSTED_KEYS` | Comma-separated signer keys that permit a provenance skip. **Operator environment, never the PR head.** |
| `KILN_COSIGN_KEY` | Signing key for publish. Empty means keyless, which needs an ambient OIDC identity. Takes any form cosign's `--key` does: a path, `env://VAR`, `k8s://ns/name`, or a KMS URI. Or `sops://<path>`: the repository's own SOPS-encrypted key, which kiln decrypts itself (see [A key per repository](#a-key-per-repository)). **Required on a self-hosted builder** — see [Signing](#signing). |
| `KILN_SIGNING_IDENTITY`, `KILN_SIGNING_KEY_FINGERPRINT` | Both set exactly when `KILN_COSIGN_KEY` is `sops://`. The identity is `keychain:<box>`: the keychain item holding the box's age identity, a reference and never the identity. The fingerprint is `sha256:<hex>`, comma-separated for a rotation's overlap: the public key(s) the box may sign with, as `kiln signing init` prints them. A key the identity opens but the fingerprint does not pin is refused. |
| `KILN_COSIGN_SIGNING_CONFIG`, `KILN_COSIGN_TRUSTED_ROOT` | Log signatures to your own Sigstore instance instead of the public one: the signing config names the log, the trusted root is what cosign checks the entry against (`cosign signing-config create`, `cosign trusted-root create`). Both or neither. See [Signing](#signing). |
| `GITHUB_TOKEN` / `GH_TOKEN` | Checks and pull request fork lookup |
| `KILN_GITHUB_APP_ID`, `KILN_GITHUB_APP_INSTALLATION_ID`, `KILN_GITHUB_APP_KEY_FILE` | A GitHub App instead of a token: short-lived installation tokens, minted as needed. `kiln app create` registers one and prints the app id and key file lines. The installation id is optional; without it kiln looks up the installation for each repository. Wins over `GITHUB_TOKEN`. See [operating](docs/operating.md#a-github-app-instead-of-a-token). |
| `KILN_PIPELINE_FROM` | Who authors `.kiln.yaml` for a run, read when the run starts. Unset: a trusted push to the watched ref follows that commit's file; pull requests, forks, tags and other branches follow this box's checkout; a tag only when its commit's file agrees with the checkout's (#374). `operator`: every run follows the checkout (so does `--pipeline`, unless `commit` is set). `commit`: every run not from a fork follows its commit's, with a warning on every run. Each run logs which pipeline governed it, and warns when the checkout is behind the watched ref. See [ADR 0005](docs/adr/0005-the-box-checkout-authors-the-pipeline.md) and [ADR 0009](docs/adr/0009-the-watched-ref-authors-its-own-pipeline.md). |
| `KILN_PROOF_KEY` | What a proof is keyed by. Unset or `commit`: a commit's own note only. `tree`: a trusted proof of another commit with the identical tree, resolved policy, toolchain and runner identity also stands in for the gate, such as the push to main after an up-to-date merge. Needs a warden with tree-scoped proofs and `KILN_TRUSTED_KEYS`; otherwise it falls back to `commit`. Every loan (`tree` or `equivalent`) is judged on the exact note object it lends, which needs warden `verify --note-object` ([warden#449](https://github.com/klarlabs-studio/warden/pull/449)), read hash-verified ([warden#455](https://github.com/klarlabs-studio/warden/pull/455)), and pinned to the watched branch as the pinned remote names it, never the clone's refs: its tip there is `--trusted-anchor`, and the tree key's push base is what the push measured from: the push's before as GitHub recorded it (repository activity, #279), else where the commit's history parts from it or from the watched branch, else the commit's first parent, always below the commit on its verified first-parent line, so the diff the policy is resolved from holds at least the commit's own change (`--push-base`, #276, [warden#465](https://github.com/klarlabs-studio/warden/pull/465)); with an older warden nothing is lent and the gate runs (#239, #269). Reuse needs the proven note on the remote: a box with no remote never reuses, and a candidate without a published note gives way to one with ([ADR 0011](docs/adr/0011-tree-reuse-tries-every-published-candidate.md), needs warden `verify --exclude` for the tree key, [warden#443](https://github.com/klarlabs-studio/warden/pull/443)). `equivalent` (alone, or `tree,equivalent`): a trusted proof of the merge result the operator gated with `warden run pre-push --merge-result origin/main` also stands in for the commit the forge's update-branch made from the same head and base (same tree, same parents), checked by warden and by kiln; needs a warden with merge-result proofs ([warden#448](https://github.com/klarlabs-studio/warden/pull/448), not yet released) and `KILN_TRUSTED_KEYS`, and any refusal, an older warden included, runs the gate ([ADR 0016](docs/adr/0016-merge-result-proofs.md)). Opt-in per box, never a pipeline field; see [ADR 0008](docs/adr/0008-tree-keyed-proofs.md). |
| `KILN_KUBECONFIG` | The one kubeconfig kiln's trusted runs may use, written by `kiln box install --kubeconfig <file>` (a least-privilege file for a `k8s://` signer or a test cluster, kept outside `~/.kube`; its own `current-context` is used, since `HELM_KUBECONTEXT` is dropped). Unset: every subprocess gets `KUBECONFIG=/dev/null`, whatever kiln inherited, including interactive runs from a shell, so nothing falls back to your default context by accident. It does not stop a hostile fork that names your credentials itself. Fork runs never see it. See [ADR 0013](docs/adr/0013-a-box-reaches-no-cluster-unless-named.md). |
| `KILN_MCP_ALLOW_RUN=1` | Permit push/tag runs on the MCP surface |
| `KILN_ADDR` | kilnd bind address (default `127.0.0.1:8088`) |
| `KILN_TOKEN` | kilnd bearer token — **required to boot** |
| `KILN_WEBHOOK_SECRET` | GitHub webhook HMAC |
| `KILN_DIR` | Repository directory for kilnd |
| `GITHUB_REPOSITORY` | `owner/name`: the box's GitHub repository (fork decisions, Checks, provenance) when no github.com `KILN_REMOTE_URL` names it; if both are set they must agree. Also the remote's URL for trusted decisions (`https://github.com/<owner/name>.git`) when `KILN_REMOTE_URL` is unset. The clone's own remote is never read for either |
| `KILN_REMOTE_URL` | The URL every trusted decision asks which commit a branch or tag names: push and tag claims, the watch's discovery, ADR 0009, `:latest` (#220). Never read from the clone, which untrusted runs can write. `kiln box install` records it in the unit |
| `KILN_REMOTE_URLS` | For `kiln watch --repos`: `<dir>=<url>` entries separated by `;` or newlines, one per repository. A fleet ignores `KILN_REMOTE_URL` and `GITHUB_REPOSITORY` |
| `KILN_WARDEN_SIGNER`, `KILN_WARDEN_SSH_KEY` | The signer of the source summary (warden's VSA) on published artifacts: unset or `local` for warden's own key, `ssh` with the absolute path of the SSH key the repository's gate signs with, its public key beside it as `<key>.pub` (kiln refuses to start otherwise, since warden would sign with its own key). Set it when the gate's warden configuration signs with an SSH key; `kiln doctor` asks warden which key the gate signs with (`warden key show`, `extends:` included) and warns when the two differ. Per process: `kiln watch --repos` refuses `ssh`, since one key would sign every repository's summaries; install one box per repository instead |
| `KILN_GIT_FILTERS` | Filter drivers a checkout may run. Empty (default) runs none, whatever the clone's or your git configuration names: an LFS path is checked out as its pointer. `lfs` runs the `git-lfs` pinned at boot (boot refuses without one), asking the pinned remote without a token |
| `KILN_PHASE_TIMEOUT` | Bound on each phase (default `45m`; `0` disables) |
| `KILN_CONFINE` | Landlock confinement of a run without secrets (pull requests) on Linux: `auto` (default; confine when the kernel can), `required` (refuse to run unconfined), `off`. Never available on macOS. See [isolation](docs/isolation.md#confinement-on-linux). |
| `KILN_CONFINE_READ` | Extra read-only directories for a confined run, separated like `PATH`, for a toolchain outside the system directories. Absolute; none may contain the home directory. |
| `KILN_BUILD_CACHE_MAX_AGE` | Prune docker build cache older than this (default `168h`; `0` disables) |
| `KILN_GOCACHE` | Base of the per-box Go build caches for the gate, tasks and releases, trimmed each tick (default `<user cache>/kiln/go-build`; an absolute path; `off` inherits `GOCACHE` and trims nothing). An explicit `GOCACHE` in kiln's environment always wins. See [operating](docs/operating.md#the-go-build-cache). |
| `KILN_GOCACHE_MAX_SIZE` | Cap on that cache after dropping entries unused for 24h (default `10GiB`; `0` keeps only the 24h sweep) |
| `KILN_MAX_PARALLEL` | Builds that may run at once on this machine, across every repository and process (default `1`; `0` disables). See [operating](docs/operating.md#concurrency). |
| `KILN_OVERSUBSCRIBED_LOAD` | Load per core at or above which a gate failure is inconclusive and retried rather than held against the commit (default `3`; `0` disables). A gate whose own processes drive the machine past it 3 times in a row is retried only daily. See [operating](docs/operating.md#inconclusive-the-machine-was-oversubscribed). |
| `KILN_ADMIT_LOAD` | Load per core at or above which a `watch` / `poll` build or a `kiln run` waits, in line and without a slot, before its gate starts (default `2`; `0` disables). See [operating](docs/operating.md#admission-waiting-for-the-machines-load). |
| `KILN_ADMIT_WAIT` | How long such a build waits for the load to drop before it is deferred to the next tick (default `10m`; `0` defers at once). |
| `KILN_TICK_EVERY` | How often the box's schedule ticks. `kiln box install` writes it from `--every`; you do not set it. A job deferred to the next tick says when the box is back, so the box that just built waits for it until then and no longer ([ADR 0010](docs/adr/0010-boxes-take-turns-for-the-build-slot.md)). Unset, as in boxes installed before it existed, the wait is 20 minutes from the deferral. |
| `KILN_SLOT_DIR` | Where the machine's build slots live (default `<user cache dir>/kiln/slots`). Every kiln meant to share the limit must use the same one. The publish lock lives beside them. |
| `KILN_BUILDKIT_IMAGE` | The BuildKit image a publish's builder runs, named with its digest (`name@sha256:<64 hex>`); default kiln's pin of buildx's own. One without a digest fails the publish. See [operating.md](docs/operating.md#a-publish-builds-on-a-builder-of-its-own). |
| `KILN_GITGUARD_DIR` | Where the git guard keeps the hashes of the git configuration a trusted run reads, taken when each box's last run without secrets started (default `<user cache dir>/kiln/gitguard`; an absolute path, a relative one is refused). Every box of one user must use the same one: they share the user's global git configuration, and `kiln doctor` warns when they do not. See [threat model](docs/threat-model.md) B2-E1. |
| `KILN_TOOLGUARD_DIR` | Where the tool guard keeps the record of the binaries on `PATH` taken when each box's last fork run (and any run without secrets in flight) started (default `<user cache dir>/kiln/toolguard`). Every box of one user must use the same one. See [threat model](docs/threat-model.md) B2-E6. |
| `KILN_TOOLGUARD_VENDOR_TEAMS` | macOS only. Developer ID team IDs, separated by commas, whose self-updates the tool guard accepts without `ack-tools`, such as `Q6L2SF6YDW` (Anthropic) for Claude Code. An update is accepted only when it is notarized, hardened, signed by that team under the recorded identifier, its code matches the code directory codesign verified, and, for an app bundle, its version is not lower. Unset, the default, accepts none. `kiln box install --trust-vendor-team TEAMID` (repeatable) writes it into the schedule. Records are shared, so give every box the same list: a box that does not trust a team still refuses an update another box accepted. See [ADR 0014](docs/adr/0014-a-vendor-signed-update-is-not-a-planted-tool.md). |
| `KILN_MIN_FREE_GB` | A watch tick builds nothing below this much free disk (default `5`; `0` disables) |
| `KILN_LOG_LEVEL` | `debug`, `info`, `warn`, `error` |

### Release notices

`kiln version` and `kiln doctor` tell you on stderr when a newer stable
release is out. The check is on by default and runs only when stdin, stdout
and stderr are terminals. CI, builds, scheduled checks, box commands and
signing skip it, as do development and prerelease builds.

Kiln makes an anonymous request only to its public
[latest release on GitHub](https://api.github.com/repos/klarlabs-studio/kiln/releases/latest).
It sends a fixed User-Agent and asks for release metadata only. It sends
no token, installed version, machine details or repository details about
your checkout. The request has a two-second limit. Kiln keeps the result
under `<user cache dir>/kiln/release-check` and tries at most once every
24 hours, including after a failed request. The notice only reports the
release version. Downloads and installations are up to you.

To turn it off, set `KILN_UPDATE_CHECK=0` or put `update_check: false` in
`<user config dir>/kiln/config.yaml`. The user config directory is
`$XDG_CONFIG_HOME` (default `~/.config`) on Linux and
`~/Library/Application Support` on macOS.

With `--json`, these commands report the result in the `update` field.
`up to date` requires a successful check or its recent cached result.
A skipped or failed check is `not checked`.

### Signing

Kiln signs with cosign in one of two modes, and the choice is the operator's,
not the pipeline's — so a `.kiln.yaml` on a fork cannot pick it.

**Keyless** is the default. cosign mints an ephemeral key, proves an OIDC
identity, and records the whole thing in the transparency log. Nothing to
store, nothing to rotate. It is the right mode wherever an identity already
exists to prove: a GitHub Actions runner, a pod with a workload identity.

**Keyed** is `KILN_COSIGN_KEY`. Kiln passes it to cosign's `--key`, so it takes
every form cosign does:

```sh
export KILN_COSIGN_KEY=/etc/kiln/cosign.key   # a key file, with COSIGN_PASSWORD
export KILN_COSIGN_KEY=env://COSIGN_PRIVATE_KEY
export KILN_COSIGN_KEY=k8s://kiln/cosign
export KILN_COSIGN_KEY=awskms://alias/kiln    # the private key never touches the box
```

**A self-hosted builder needs the keyed mode.** With no identity to present,
keyless cosign falls back to the browser device flow — and that is a hang, not
an error: the publish sits there until the code expires several minutes later.
On a tag that builds several images, the result is a tag where some images are
signed and some are not, which has to be repaired by hand. `kiln doctor`
reports the mode in effect and warns when it cannot work unattended.

**Where the signature is logged.** Keyed is not private: cosign still writes
each signature and attestation to the public Sigstore transparency log — the
digest, the public key and a time, not the image name or the source. To keep
entries in your own log, run a Rekor of your own and point kiln at it:

```sh
export KILN_COSIGN_SIGNING_CONFIG=/etc/kiln/signing_config.json  # which log to write
export KILN_COSIGN_TRUSTED_ROOT=/etc/kiln/trusted_root.json      # which log to believe
```

Both, or neither: cosign checks the entry it has just written before it pushes
anything, and against the public root an entry in your log does not count.
`kiln doctor` says which log is in use. Verifiers need the same trusted root.

Generate a key pair with `cosign generate-key-pair`; keep `cosign.pub` for
verification (`kiln verify --key cosign.pub`, and RollOps' apply-time check).
An encrypted key needs `COSIGN_PASSWORD` in the environment — cosign otherwise
prompts, which is the same hang in a different place. An unencrypted key needs
`COSIGN_PASSWORD` **set and empty**, not left unset.

### A key per repository

A box can sign with a key of the repository's own, committed encrypted
([ADR 0012](docs/adr/0012-per-repository-signing-keys-under-sops-and-age.md)):

```sh
export KILN_COSIGN_KEY=sops://.kiln/signing/cosign.key.sops.json
export KILN_SIGNING_IDENTITY=keychain:armada
export KILN_SIGNING_KEY_FINGERPRINT=sha256:…   # as `kiln signing init` printed it
```

Set up once per box, in the repository it publishes:

```sh
kiln signing identity --box armada   # post-quantum age identity into the keychain; prints the age1pq1… recipient
kiln signing init --box armada     # writes .kiln/signing/cosign.key.sops.json and cosign.pub
kiln signing reencrypt --box armada  # the same key, encrypted again to post-quantum recipients only
```

kiln encrypts only to post-quantum recipients (age 1.4 deprecates X25519;
sops 3.11 and later read them). A key encrypted to a classic recipient still
opens, with a warning at each publish and in `kiln doctor`; rotate it as
[docs/signing-key-rotation.md](docs/signing-key-rotation.md) describes (#272).

Neither command prints, logs or writes key material: the identity goes from
memory to the keychain on stdin, and the cosign key from memory into the SOPS
file. Commit both files in a pull request. `kiln doctor` runs the publish's own
check on the watched branch (the key decrypts with the item and is the pinned
one, then is zeroed), and flags a box whose runs still get a cluster
credential (`KILN_KUBECONFIG`, `k8s://`).

The file is a SOPS document encrypted to the box's age recipient. The age
identity is a keychain item (service `de.klarlabs.kiln.signing`, account the
box), read through `/usr/bin/security`. kiln reads the file from the commit it
publishes (with git's replace refs off), decrypts it in its own process, and
signs only if its public key is one the box pins. It does that once before the
build, so a box that cannot sign fails before it pushes, and again after the
push, handing the key to each cosign signing call through a pipe on fd 3. No other process gets it, and nothing is written to
disk. If anything is missing, the publish fails. It never falls back to
another key or to keyless. Binary releases are refused on such a box:
goreleaser runs repository hooks in the process that would sign. Read the
ADR's finding S3 before relying on it. Moving a box from `k8s://` to its own
key, with the RollOps side, is [`docs/signing-migration.md`](docs/signing-migration.md). On a box whose builds run as the same
user, a build step can reach the identity.

---

## Isolation

Policy is a function of event and fork, enforced in the engine — **not** in the pipeline file. A `.kiln.yaml` edited on a fork pull request to demand a publish gets overruled, not obeyed.

| Event | Fork | Secrets | Publish | Provenance skip | Installed dependencies |
|---|---|---|---|---|---|
| `pull_request` | yes | no | no | no | no |
| `pull_request` | no | no | no | yes | dependency directories only |
| `push` / `tag` | — | yes | yes | yes | everything in `prove.materialize` |

Without `GITHUB_TOKEN`, every pull request is treated as a fork. Fork pull requests run the gate with a scrubbed environment: no registry credentials, no token, no agent socket.

A same-repo pull request may skip the re-prove but still may not publish. An image built from an unmerged head is one nobody should be able to ship. Its gate gets the clone's `node_modules` or `.venv` when [`prove.materialize`](docs/configuration.md#provematerialize) names them, and nothing else from that list.

---

## The provenance chain

Two statements, one chain, and both are now verifiable by anyone — not just by
the machine that built the artifact.

1. **Warden's note** on the commit: the configured checks ran and passed.
2. **Kiln's attestation** on the artifact: it was built from that commit — and
   whether this build ran the checks or inherited a trusted note.

The second is a [SLSA v1](https://slsa.dev/provenance/v1) predicate in an
in-toto statement, attached with `cosign attest` to the image digest (and to a
release's `checksums.txt` as `provenance.intoto.jsonl`). It pins the commit as
a `gitCommit` resolved dependency, which is exactly what Warden's note is bound
to — that shared commit is what makes the two statements one chain.

```bash
kiln verify ghcr.io/felixgeelhaar/glossa-api@sha256:… --key cosign.pub --dir .
```

```
  ok       signature    cosign accepted the pinned key
  ok       provenance   built from c3f7aca on refs/tags/v0.2.0
  ok       builder      https://github.com/klarlabs-studio/kiln@v0.1.0
  ok       source gate  warden note on c3f7aca

chain verified end to end
```

Each link is reported separately and a break in one does not hide the others —
"the signature is fine but the source gate is missing" is a far more useful
answer than "invalid". The **builder** link is not ceremony: cosign proves a
trusted key signed *an* attestation, not what it says, so anything reading
kiln's `sourceGate` field must first confirm kiln wrote it.

Exit codes: `0` verified, `2` a link broke. A link that could not be checked —
no local clone for the note, no cosign — is reported as `unknown`, and an
unchecked *signature* is a failure while an unchecked *source gate* is a
caveat: the artifact really is signed either way.

Verifying a binary release works on the downloaded files instead:

```bash
cosign verify-blob-attestation --key cosign.pub \
  --type https://slsa.dev/provenance/v1 \
  --bundle provenance.intoto.jsonl checksums.txt
```

That is for a release **kiln published** — its publisher writes
`provenance.intoto.jsonl` beside the checksums and signs with the key you
gave it.

Kiln's own releases are not among them: they are cut by goreleaser in
`release.yml` and signed keylessly, so they carry `checksums.txt.bundle` and
no `cosign.pub`. Verifying those is the `cosign verify-blob` command at the
top of this README. Pointing the command above at a kiln release fails on a
missing file, which looks like a verification failure and is not one.

### Verifying offline

An air-gapped consumer verifies from a saved copy instead of the registry.
On a connected machine, save the image with its signatures and attestations;
carry the directory and a pinned trusted root across:

```bash
cosign save --dir app-saved ghcr.io/acme/app@sha256:…
kiln verify --policy policy.yaml --bundle app-saved ghcr.io/acme/app@sha256:…
```

The chain is the same as online: signature, provenance, builder, origin and
the gate's signed summary, checked by `cosign --local-image` against the
trusted root, with no registry and no transparency-log lookup. Kiln refuses a
saved copy that doesn't hold the digest you named, and refuses `--bundle`
without a pinned trusted root (`--trusted-root`, or `signature.trustedRoot`
in the policy), since cosign would otherwise fetch the public one online. For
the public Sigstore instance, save its `trusted_root.json` alongside.

### Verifying without kiln

Producing provenance means changing how you build. **Checking it does not** —
and `kiln verify --policy` is deliberately usable by somebody who runs kiln
nowhere, against artifacts kiln did not build:

```bash
kiln verify --policy policy.yaml ghcr.io/you/app@sha256:…
```

```yaml
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  identity: https://github.com/you/app/.github/workflows/release.yml@refs/tags/v1.4.0
  issuer: https://token.actions.githubusercontent.com
provenance:
  builders: [https://github.com/actions/runner]   # or kiln, or both
source:
  keys: ["<base64 ed25519, as `warden key show` prints it>"]
  gates: [https://warden.klarlabs.de]
  levels: [WARDEN_SOURCE_SIGNED]
  required: true
```

Three more fields cover the cases a verifier hits first:

```yaml
signature:
  keys: [cosign-2026.pub, cosign-2027.pub]   # a key rotation: either may have signed
  trustedRoot: trusted_root.json             # signed into your own transparency log
  provenanceOnly: true                       # an attested image with no signature of its own
```

**`provenanceOnly`** is for images GitHub Actions attests with
`actions/attest-build-provenance`, which signs a provenance attestation and
no image signature. The signature link is then reported as not required by
the policy. The attestation must still be signed by the identity and issuer
(or key) above, and made by one of `provenance.builders`, which the line
requires. Without it a missing image signature fails, as before.

**Rotation** lists the old and the new key for the overlap; the report names
the one that verified, so you know when nothing signed by the old key is still
being checked. On the command line, `--key old.pub,new.pub`.

The gate's own key rotates too (warden), and there the old key gets a bound:

```yaml
source:
  keys: ["<the gate's current key>"]
  retiredKeys:
    - key: "<the retired key, base64 ed25519>"
      lastSigned: <the full id of the last commit it signed for, SHA-1 or SHA-256>
```

A summary the retired key signed counts only for `lastSigned` or an ancestor
of it, so one it signs after its retirement is refused. That needs the commit
graph: pass `--dir <clone>`, and without it kiln refuses that summary and says
so. The current key still needs no clone. **`trustedRoot`**
is for artifacts a box signed into its own Rekor (`KILN_COSIGN_SIGNING_CONFIG`):
without it cosign refuses the log entry, and kiln says that this is the fix
rather than reporting a forgery.

Three things make this worth having over a shell script full of cosign flags:

**The rules are in your repository, in a diff.** A policy exists so the check
does not depend on what somebody typed into a pipeline step, so a flag that
contradicts the file is a usage error rather than a silent override. A
misspelled key is a load error, not a rule that quietly checks nothing.

**The source verdict is checked against the gate's own signature, read off the
artifact.** No clone, no `warden` binary, no trust in whoever attached it —
cosign fetches the envelope, ed25519 settles it. `verify-attestation` would
check the signature of whoever *attached* the summary, which is exactly the one
that does not matter. Every configured key is tried rather than the one the
envelope names, because a DSSE `keyid` is attacker-controlled metadata.

**The commit join is enforced.** Two verified claims about two different
commits are not a chain: without it, a summary for a well-gated commit could
ride on an artifact built from an ungated one and both signatures would check
out.

`--json` emits the report for a job that has to act on which link broke; the
exit code is unchanged and the message goes to stderr, so stdout stays
parseable. Full example: [`examples/policy.example.yaml`](examples/policy.example.yaml).

---

## One run

```
queued → isolating → proving → publishing → succeeded | failed
```

Prove and publish each check the commit out into their own disposable worktree. A dirty operator checkout can never leak into a signed artifact.

The provenance skip requires **both** that policy allows it and that `warden verify --require-signed --key $KILN_TRUSTED_KEYS` passes. No pinned keys means no skip: an unpinned verify would accept a note signed by a key the pull request author generated five minutes ago.

A skipped re-prove is recorded in the attestation as `sourceGate.reproved: false`, so the distinction between "these checks ran for this artifact" and "this artifact inherited a verdict" survives all the way to whoever verifies it.

---

## Publish contract

### Images

`image:` is any registry — GHCR, Docker Hub (`docker.io/you/app`, or just
`you/app`), ECR, Harbor, one on your own box. Kiln never logs in: it uses the
credentials docker and cosign already have, and `kiln doctor` says before the
build whether the registries in your pipeline have any. See
[`docs/configuration.md`](docs/configuration.md#image--any-registry-not-just-ghcr).

Every successful image publish produces an **immutable sha tag plus at least one moving tag**.

| Tag | Example | RollOps |
|---|---|---|
| sha | `ghcr.io/felixgeelhaar/glossa-api:sha-abc1234` | pin |
| latest | `…:latest` | `imagePolicy.mode: digest` |
| semver | `…:v0.2.0` | `imagePolicy.mode: minor` |

A sha-only tag list is a config error: `imagePolicy` cannot follow a moving target that never moves.

Cosign signs the **digest**, not a tag.

### Binaries

`kind: binaries` delegates cross-compilation, archives, checksums, the changelog and the GitHub Release to **goreleaser** — kiln invents a second release language no more than it invents a second check language. What kiln adds is the guarantee: it reads `.goreleaser.yaml` before building and **refuses to release a config with no `signs:` block**, so a verifiable release stops depending on whether somebody remembered.

The release's identity is the digest of its `checksums.txt`, which covers every archive. That is what lands in the ledger and the Check.

Both kinds report through one **`Kiln / Publish`** check: one commit, one event, one verdict. Check names are a contract — **`Kiln / Prove`** and **`Kiln / Publish`** — and branch protection and RollOps' PR writeback wait on them, so renaming one needs a migration note.

### Division of labour

| File | Owner | Says |
|---|---|---|
| `.warden.yaml` | Warden | what "passing" means |
| `.goreleaser.yaml` | GoReleaser | how binaries are built and released |
| `.kiln.yaml` | Kiln | what to publish, and which events route where |

Versioning and release governance stay with **relicta**; kiln neither picks a version nor writes the notes.

---

## Surfaces

Same engine, four ways in.

### CLI — primary

| Command | Role |
|---|---|
| `kiln version` | Version, commit, build date |
| `kiln doctor` | Validate YAML, print the tag plan, check the toolchain. Runs nothing. |
| `kiln run --sha S --event E` | One-shot build. `--sha HEAD` resolves via git. |
| `kiln watch --once \| --every D` | Fetch branch, PR heads and tags; skip what already succeeded and tags a newer release on their major line overtook |
| `kiln watch --repos /srv/*` | The same across a fleet, from one process |
| `kiln poll` | Branch-only subset of watch; needs no token at all |
| `kiln status [run-id]` | Read the ledger. `--box NAME\|auto` reads an installed box's ledger instead |
| `kiln box install\|status\|uninstall` | A launchd or systemd schedule for this repository. `install --trust-vendor-team TEAMID` lets the tool guard accept that Developer ID team's notarized self-updates ([ADR 0014](docs/adr/0014-a-vendor-signed-update-is-not-a-planted-tool.md)); `status` lists the vendor updates it accepted. `install --user auto` writes, for you to review and run with sudo, the steps that move it to a user of its own, `_kiln-<box>` ([ADR 0015](docs/adr/0015-boxes-run-as-their-own-user.md), [ADR 0017](docs/adr/0017-a-user-per-box.md)); `--docker-host` pins the engine that user will start, and `repin --docker-host` prints the steps that point a moved box at another engine |
| `kiln box list` / `kiln box log` | The boxes on this machine; the last lines of one's tick log |
| `kiln box ack-tools [--box NAME\|auto \| --all]` | Accept binaries that appeared or changed on a user-writable `PATH` directory since a fork run started (a `brew upgrade`, a `go install`), so trusted runs start again. Names every path it accepts (#167). Not needed on macOS for the notarized self-update of a vendor whose team is in `KILN_TOOLGUARD_VENDOR_TEAMS`, which the guard accepts, logs and lists here and in `kiln box status` ([ADR 0014](docs/adr/0014-a-vendor-signed-update-is-not-a-planted-tool.md)) |
| `kiln box tools-report [--box NAME\|auto \| --all] [--acknowledged] [--json]` | Read-only: the tool guard's records, which run took each, how it ended and how far it was observed, each path it refuses and whether the file that path ran when recorded is still as recorded. `--acknowledged`: the records `ack-tools` replaced, as kept (#314). Accepts nothing; see [Refused: a binary on PATH changed](docs/operating.md#refused-a-binary-on-path-changed-tool-guard) (#179) |
| `kiln retry --box NAME\|auto --sha FULL-ID [--reason TEXT]` | Ask one box to run one commit again at its next tick, once, through every check (no gate skipped). Only you can ask once the box runs as its own user; no MCP tool. See [Run a commit again now](docs/operating.md#run-a-commit-again-now-kiln-retry) (#194, ADR 0018) |
| `kiln verify <ref>` | Walk a published artifact's whole provenance chain. `--policy` for artifacts kiln did not build; `--json` for a gate; `--bundle DIR` offline from a `cosign save` copy |
| `kiln prune [--dry-run]` | Reclaim local docker disk for this pipeline |
| `kiln mcp serve` | Stdio MCP |

Exit codes: `0` ok, `2` the gate rejected the change, `3` configuration or toolchain, `64` usage, `69` the box is too full to build, `75` another kiln holds the repository. Cron can tell "your code is wrong" from "this machine is broken".

Ctrl-C cancels through `signal.NotifyContext`, so worktrees are cleaned up rather than leaked. Logs are bolt JSON on **stderr**.

### MCP — agents

| Tool | Access |
|---|---|
| `kiln_doctor` | Read-only |
| `kiln_status` | Read-only; `box` reads an installed box's ledger |
| `kiln_runs` | Read-only (`kiln status --list --json`) |
| `kiln_boxes` | Read-only (`kiln box list --json`) |
| `kiln_box_log` | Read-only (`kiln box log`) |
| `kiln_verify` | Read-only (`kiln verify --json`) |
| `kiln_plan` | Read-only (`kiln doctor --config-only --sha --ref`) |
| `kiln_attest` | Read-only: prints the predicate (`kiln attest`) |
| `kiln_tools_report` | Read-only: the tool guard's records and what they refuse (`kiln box tools-report --json`); with `acknowledged`, the records acknowledgements replaced |
| `kiln_run` | Pull request prove always; push/tag refused unless `KILN_MCP_ALLOW_RUN=1` |

The tools that stand for a command run that command in-process, so their output and exit codes (`exit_code` in the result) are the CLI's. `login`, `app`, `init`, `watch`, `poll`, `prune`, `box install/uninstall` and `box ack-tools` have no tool: they store credentials, write the repository, run for ever, delete, change the machine's schedule, or accept binaries trusted runs will execute. A test fails when a new command has neither a tool nor a stated exemption.

There is no deploy tool, and adding one would be a category error.

### HTTP (`kilnd`) — optional

Cron plus `kiln watch --once` stays the daemon-less default. `kilnd` is for operators who already run a process.

| Route | Auth |
|---|---|
| `GET /healthz`, `/readyz` | none |
| `POST /v1/run` | Bearer `KILN_TOKEN` |
| `GET /v1/runs/{id}`, `GET /v1/runs` | Bearer |
| `POST /v1/github/webhook` | HMAC-SHA256 `KILN_WEBHOOK_SECRET` |

The webhook answers 202 and builds in the background: GitHub's ten-second delivery window is not the build budget. A missing secret is the same 401 as a forged signature.

### GitHub — the human UI

Kiln posts Checks. There is no Kiln web app in OSS, and there does not need to be — humans have the pull request page, agents have MCP, operators have the CLI.

---

## Unattended

Three things make a box safe to leave alone for months.

**One build at a time per repository.** Overlap is not an edge case under cron:
a five-minute build on a one-minute schedule produces five kilns on one
checkout, all deciding the head is unbuilt because none has finished writing a
success yet. An exclusive `flock` per repository serialises them, and the
kernel drops it if a process dies. What "busy" means depends on who asked —
`kiln run` refuses (exit 75, naming the holder), `kiln watch` skips and exits
0, `kilnd` waits. Read-only commands and `--dry-run` never take it.

**Every phase is bounded.** `KILN_PHASE_TIMEOUT` (default 45m) caps the gate
and each artifact's publish separately, so a docker pull that stops answering
cannot pin a watcher. A timeout is reported distinctly from a failure: one
means fix the code, the other means look at the machine.

**Abandoned worktrees are collected.** A run cleans up after itself, but not
through SIGKILL or an OOM kill. Each tick reaps kiln-prefixed temp directories
older than a day, skipping any a live process still holds a lock on — the
kernel drops that lock when a build dies, so the leavings become collectable
without anything having to notice.

**Docker disk is reclaimed.** Each tick keeps the last `keep:` sha-tagged
builds of the images this pipeline publishes (default 10) and prunes build
cache older than `KILN_BUILD_CACHE_MAX_AGE` (default 168h) — usually the
larger reclaim of the two. It never touches a moving tag, never a repository
kiln does not publish, and **never a registry**: a local image is a re-pull
away, a deleted registry digest is a rollback RollOps can no longer perform.

**The box log is bounded.** Once `.kiln/box.log` passes 5 MiB, the next tick
moves it to `box.log.1` and keeps three generations, about 20 MiB per box.
Boxes installed by an older kiln get this on upgrade, without reinstalling.

**The Go build cache is kiln's own.** Builds run with `GOCACHE` set to
`<user cache>/kiln/go-build` instead of sharing yours, and each tick drops
entries unused for 24h, then the least recently used beyond
`KILN_GOCACHE_MAX_SIZE` (default 10GiB). `go test -race` on every commit used
to grow the operator's cache by tens of gigabytes a day.

**A sick box says so once.** Below `KILN_MIN_FREE_GB` free (default 5) a tick
builds nothing and exits 69; while docker is not answering, jobs that need it
are deferred rather than failed. Neither is recorded against a commit.

```cron
*/5 * * * *  cd /srv/glossa && /usr/local/bin/kiln watch --once >> /var/log/kiln.log 2>&1
```

Each tick recomputes the full set of interesting refs and drops the ones a **successful** run already covers, so a missed tick self-heals and a doubled tick is a no-op. A failed run is retried: hourly when the box was at fault, and when the commit was, once its inputs (kiln, tool versions, pipeline) change or a day passes — see [operating](docs/operating.md). A task whose script the commit predates is recorded as not applicable rather than failed, so an old pull request is not retried forever (its check stays red, so branch protection still holds). One failing job does not stop the others — otherwise anybody who can open a pull request could halt the pipeline.

---

## Documentation

- [`docs/configuration.md`](docs/configuration.md) — the full `.kiln.yaml` schema
- [`docs/isolation.md`](docs/isolation.md) — the trust model, in detail
- [`docs/threat-model.md`](docs/threat-model.md) — assets, trust boundaries, STRIDE per boundary, and the open security gaps
- [`docs/operating.md`](docs/operating.md) — running it unattended, kilnd, troubleshooting
- [`docs/rollops-handoff.md`](docs/rollops-handoff.md) — what RollOps consumes
- [`docs/competitive.md`](docs/competitive.md) — the OSS CI landscape, and where kiln loses

---

## Boundaries

Kiln has no apply, canary, drift or rollback, and will not grow them. It does not implement an Actions runner protocol. It does not read a second check language — `tasks:` is automation, not checks, and **a task cannot mint provenance**: the signed artifacts of a run are exactly what `publish:` produced. OSS is single-tenant and self-hosted; named workspaces, billing and hosted workers belong in Studio.

Out of this MVP: UI/dashboard, named workspaces, billing, hosted workers, macOS runners, SQLite, gRPC. (in-toto/SLSA export was on this list and has since shipped — see [The provenance chain](#the-provenance-chain).)

## License

Licensed under the [Apache License 2.0](LICENSE). Copyright 2026 Klarlabs.
Releases published under the MIT licence keep it.

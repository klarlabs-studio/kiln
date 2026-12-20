# ADR 0012: Per-repository signing keys under SOPS and age

- Status: proposed (2026-12-13)
- Deciders: owner
- Implements: owner decision of 2026-12-11 (binding): signing keys move to
  SOPS and age, one key per repository; the encrypted cosign key is committed
  in the repository; the age identity lives in a dedicated keychain item
  outside build workspaces; the cluster holds only public keys
- Related: [ADR 0001](0001-artifact-key-rotation.md) (key lists on the
  verifier), [ADR 0002](0002-kiln-rollops-handoff.md) (RollOps verifies),
  [threat model](../threat-model.md) A1, B2-I2, B4-E1, #167 (the Lima VM)

## Context

Every publishing box signs with one shared key read from the production
cluster:

```text
KILN_COSIGN_KEY=k8s://signing/cosign-key
KUBECONFIG=~/.kube/kiln-signer.config
```

Read from the launchd units on 2026-12-13: armada, dispatch,
kraftsport-coach, pet-medical, nox-intelligence, tokenops-team, vorhut and
skene carry both. commerce-service and senat-os carry the `KUBECONFIG` but
no `KILN_COSIGN_KEY`. Their pipelines say `sign: cosign`, so a tag would
sign keyless, which on a launchd box is a device flow nobody answers. Their
last runs were pull requests and main pushes that don't publish, so neither
has failed on it yet.

Each box runs `kiln watch` as the operator's own macOS user. What that gives
a build step:

- **Push and tag runs** inherit kiln's environment unchanged
  (`prove.go` `env`, `task.go`, isolation row `push / tag`). Every
  `prove.setup` line, warden step, task, dependency install script and
  goreleaser hook of a trusted run has `KUBECONFIG` pointing at a credential
  for a production namespace. Code reaches a trusted run by being merged,
  and agents author much of what is merged.
- **Pull-request runs** get a scrubbed environment (`KUBECONFIG` is on the
  scrub list), but on macOS nothing confines them (threat model B2-I2). The
  kubeconfig file is one `cat` away.

That breaks the owner's rule that only RollOps touches production. It also
means one key signs for every repository, so a compromise of any box signs
for all of them.

## Decision

### The key and where it lives

- **One cosign key pair per repository.** The private key is generated with
  an empty cosign password and encrypted with SOPS to the box's age
  recipient. The encryption at rest is SOPS. A second password would need a
  second secret beside the identity and would protect nothing the identity
  doesn't.
- **Committed in the repository:** `.kiln/signing/cosign.key.sops.json` (SOPS
  JSON, binary mode, a single `data` value) and `.kiln/signing/cosign.pub`.
  Both are public. The ciphertext is useless without the identity.
- **The age identity** is a generic password in the operator's login
  keychain: service `de.klarlabs.kiln.signing`, account the box name (for
  example `armada`). It is never written to a file, a plist, a shell profile
  or anywhere under a checkout. It is stored through `security -i` on stdin,
  so it never appears in an argv either. kiln runs `/usr/bin/security` by
  absolute path, never whichever `security` comes first on `PATH`.
- **The cluster holds only public keys.** RollOps owns them (see "What
  RollOps verifies"). No box holds a credential to any cluster.

### Configuration

All three settings come from the operator's environment (the launchd unit),
never from `.kiln.yaml`, which a commit controls:

```text
KILN_COSIGN_KEY=sops://.kiln/signing/cosign.key.sops.json
KILN_SIGNING_IDENTITY=keychain:armada
KILN_SIGNING_KEY_FINGERPRINT=sha256:<hex>
```

The fingerprint pins the public key the box signs with, as `kiln signing init`
prints it (comma-separated for a rotation's overlap). kiln derives the public
key from what it decrypted and signs only with a pinned one. Without the pin,
any key the identity opens would do: another repository's key encrypted to
the same box, or an old one from history. A value of `KILN_SIGNING_IDENTITY`
that holds an age identity anywhere, in any case, is refused without echoing
it, and `kiln box install` leaves it out of the unit.

`sops://` takes a path relative to the repository root. kiln reads it from the
git object store at the commit being published (`git ls-tree`, then `git
cat-file -s` and `git cat-file blob` on that blob), never from the worktree
the build ran in, and a symlink isn't followed. The object store is not
beyond a build step's reach, though: the clone's `.git` is shared and
writable, and a replace ref (`git replace <blob> <other>`) would make git
answer with another object. kiln runs every git with `core.useReplaceRefs`
off, so the commit's own blob is what it reads. The same trick against a
trusted build's content predates this ADR and is #228.

### Who can read what

| Material | Who reads it | Who must not |
|---|---|---|
| age identity | the kiln process, before the build and at signing time, from the keychain item | any child process: no task, step, warden, docker, goreleaser, sops, cosign; no file anywhere |
| decrypted cosign key | the kiln process (one `[]byte`); the `cosign` child that signs, through an inherited pipe | every other child; the environment of any process; any file, in the workspace or a temp directory |
| encrypted key and public key | anyone (committed) | — |

### How the key reaches cosign

0. **Before the build**, kiln runs steps 1 and 2 and the pin check, then
   zeroes the key. So a box that cannot sign finds out before anything is
   pushed: a missing or wrong identity, a MAC that doesn't authenticate, a
   plaintext that isn't a key, a key it doesn't pin. Finding these after
   `docker push` would leave an unsigned image and a moved tag behind.
   After the push, steps 1 to 3 run again, for the signing calls.
1. kiln reads the identity from the keychain item into memory.
2. kiln decrypts the SOPS document **in-process** with `filippo.io/age`. The
   format is SOPS's own (AES-256-GCM data key, age-wrapped, MAC checked), so
   operators keep using the `sops` CLI to inspect, re-encrypt and rotate. The
   `sops` binary is not involved at signing time. Handing it the identity
   would mean `SOPS_AGE_KEY` in a child's environment or a key file on disk.
3. For each cosign invocation, kiln creates a pipe, writes the PEM into it,
   closes the write end and starts cosign with the read end as fd 3:
   `cosign sign --key /dev/fd/3 …` with `COSIGN_PASSWORD=` (empty). cosign
   reads the pipe once and the data is gone. A retry gets a new pipe.
   (Checked with cosign v3.1.6: `sign-blob --key /dev/fd/3` signs from a pipe,
   and `verify-blob` accepts the result.)
4. Not `env://`. A process's environment can be read by every process of the
   same user for as long as it runs (`ps -E` on macOS,
   `/proc/<pid>/environ` on Linux). Every grandchild inherits it too, and
   cosign starts docker credential helpers.
5. The identity and the plaintext key are zeroed as soon as the publish
   phase ends, success or failure. See finding S11 for what Go can't
   guarantee.

The image path (`sign`, `attest`, SBOM attach) is the whole of kiln's own
signing. goreleaser releases sign from `.goreleaser.yaml` inside goreleaser,
which also runs repository-authored hooks. kiln never hands it a repository
key: a `binaries` artifact on a box with a `sops://` key is refused (S7). No
publishing box releases binaries today.

### Failure modes: closed, and named

Every one fails the publish (or the boot) with a sentence that names what is
missing. **None falls back to `k8s://`, `env://`, a key file or keyless.** In
`sops://` mode there is no code path to any other key source.

| Condition | When | Result |
|---|---|---|
| `KILN_COSIGN_KEY=sops://…` without `KILN_SIGNING_IDENTITY` | boot | refused |
| `KILN_SIGNING_IDENTITY` with a non-`sops://` key | boot | refused (a half-done migration) |
| `sops://` path absolute, or containing `..` | boot | refused |
| `sops://` key without `KILN_SIGNING_KEY_FINGERPRINT`, or a malformed one | boot | refused |
| `KILN_SIGNING_IDENTITY` holding an age identity | boot | refused, the value not echoed |
| keychain item missing | publish, before the build | fails: names the service and account, and the command that creates it |
| keychain doesn't answer within 5s (a dialog) | publish | fails as blocked, as `credstore` does |
| file missing at the commit, not a regular blob, or over 64 KiB (size asked before reading) | publish, before the build | fails |
| no age stanza decrypts with the identity | publish, before the build | fails, naming the identity's **public** recipient |
| MAC or GCM tag mismatch (tampered) | publish, before the build | fails |
| plaintext isn't a private-key PEM | publish, before the build | fails without echoing it |
| the key's public half isn't pinned | publish, before the build | fails, naming both fingerprints |
| `binaries` artifact with a `sops://` key | publish preflight | refused (S7) |

`kiln doctor` reports the source and runs the publish's own check on the
watched branch as last fetched (not the box checkout's `HEAD`, which nothing
moves; ADR 0009): the key decrypts with the identity and is the pinned one,
then it is zeroed.
It flags a publishing box whose runs still get a cluster credential (an
opted-in `KILN_KUBECONFIG`, ADR 0013, or a `k8s://` key), and fails one that
carries an age identity in sops's own variables (`SOPS_AGE_KEY`,
`SOPS_AGE_KEY_FILE`, `SOPS_AGE_KEY_CMD`), which every push and tag build
step would inherit, or has sops's default key file on disk.

### Rotation and revocation

- **Rotating a repository key** is ADR 0001's overlap. (1) RollOps adds the
  new public key to that application's verification list, and the box's
  `KILN_SIGNING_KEY_FINGERPRINT` lists both keys. (2) A repository PR
  replaces `cosign.key.sops.json` and `cosign.pub`. The box signs with the
  new key from the next tag. (3) Wait out the deploy window. (4) RollOps
  removes the old public key, and the box's pin drops it.
- **Rotating the age identity** (a box rebuilt, or routine). Create the new
  item, then re-encrypt the repository's file to the new recipient (`sops
  updatekeys`, or `kiln signing reencrypt`), merge, delete the old
  item. The cosign key doesn't change, and verifiers see nothing.
- **Classic recipients (#272).** A key that was ever encrypted to a classic
  X25519 recipient is rotated, not only re-encrypted: its classic ciphertext
  stays in git history and falls with X25519. kiln encrypts to post-quantum
  recipients only, opens a classic file but warns at every publish and in
  `kiln doctor`, and [signing-key-rotation](../signing-key-rotation.md) is
  the runbook.
- **Identity compromised.** Every key ever encrypted to that identity is
  compromised. That includes earlier versions, which stay in git history.
  Re-encrypting is not enough: rotate the cosign key as above and revoke the
  old one.
- **Revocation** is RollOps removing the public key. An image signed only by
  a revoked key fails admission at its next apply. Re-signing it is a new
  tag, since old tags are not rebuilt (`docs/operating.md`).

### What RollOps verifies

This is a handoff, because only RollOps touches production. The steps are in
`docs/signing-migration.md`.

- Each application is verified with **its own repository's** public key
  list, never a cluster-wide union (S9). RollOps already has the per-watch
  half of this: `admissionKeyFile` (RollOps ADR-0013, v1.2.2). It lacks a key
  **list** per watch for rotation overlap, and its deploy-time artifact gate
  still checks with the fleet key, so that gate stays off until it is scoped
  per watch.
- Public keys come from RollOps' own reviewed configuration, never from the
  repository at the commit being deployed (S8).
- The rest of the chain is unchanged: provenance from an allowed builder,
  whose source repository matches the application; the warden source gate
  (ADR 0002).
- After cutover, RollOps deletes the `signing/cosign-key` Secret and the
  `kiln-signer` credential, and the hosts delete `~/.kube/kiln-signer.config`.

## Threat model findings

Severity is the residual risk once this ADR is implemented. "Blocking" means
the owner's condition for a release or a box rollout is not met until the
finding is fixed or explicitly accepted.

| # | Finding | Severity | Resolution |
|---|---|---|---|
| S1 | Trusted build steps inherit `KUBECONFIG` with a production-namespace credential. PR steps on macOS read the file from disk | High today | Fixed by the migration: no box carries a cluster credential. `kiln doctor` flags any that still does |
| S2 | One key signs for every repository | High today | Fixed: one key per repository; RollOps binds key to application (S9) |
| **S3** | **Same uid.** Every process of the box user can obtain the age identity, and through it the repository key. `security find-generic-password -w` must be on the item's access list for kiln to read it unattended. Measured 2026-12-13: an item whose `-T` names one other app blocks `security` on a dialog. So any build step can run the same command. Reading through Security.framework with an access list naming kiln alone doesn't close it: a build step can run kiln itself with a crafted environment (another box's account, a planted `cosign` that receives fd 3). All boxes share one macOS user and one login keychain, so per-box item names don't separate boxes either. Reachable from trusted build steps, from same-repo and agent PR steps (unconfined on macOS), and from an approved fork's steps | **High, blocking (narrowed by ADR 0015)** | A dedicated box user ([ADR 0015](0015-boxes-run-as-their-own-user.md), #227) removes the operator's home credentials and login keychain from every box process, once every box on the machine has moved and none uses the operator's Docker Desktop. It does not separate builds from signing: every build step of every trust level still runs as the box user, which holds the age identity, so this row stays blocking. Closing it needs (a) every build step in the Lima VM, the host only signing the digest, or (b) a signer user separate from the build user, reached over a socket that verifies the warden note before it signs; ADR 0015 is the prerequisite for (b). Until then (c), the owner may accept it for an interim |
| S4 | `env://` hands the key to a readable environment and to every grandchild | — | Fixed: a pipe on fd 3, one read per invocation |
| S5 | Decrypting with the `sops` binary puts the identity in a child's environment or a file | — | Fixed: in-process decryption; the identity never leaves kiln. An operator who uses the `sops` CLI may still set its identity variables: `SOPS_AGE_KEY`, `SOPS_AGE_KEY_FILE` and `SOPS_AGE_KEY_CMD` are scrubbed from every run without secrets, and `kiln doctor` fails a repository-key box that carries one |
| S6 | A temp key file is readable by the same uid and survives a crash | — | Fixed: no file is ever written. Tested by a file-system probe of the worktree and `TMPDIR` |
| S7 | goreleaser runs repository hooks in the process tree that performs `signs:` | — | Fixed: kiln never passes a repository key to goreleaser; `binaries` with `sops://` is refused |
| S8 | A commit can replace the encrypted key with one of its own, encrypted to the public recipient | Low | Refused: kiln signs only with the key the box pins (`KILN_SIGNING_KEY_FINGERPRINT`), and finds a swapped key before the build. Verifiers are the second line: they never take keys from the repository (handoff). Replace refs are off, so a build step can't swap the blob kiln reads either. `kiln signing init --reencrypt` keeps only the key whose public half is committed and pinned |
| S9 | A cluster-wide key union lets repository A's key sign what deploys as B | Medium until RollOps binds keys | Handoff: per-application key lists |
| S10 | Encrypted keys stay in git history forever | Low | Documented: an identity compromise means rotating cosign keys, not only re-encrypting |
| S11 | Go can't guarantee erasure: age keeps its own copy of the identity, and the GC may have moved buffers | Low | One `[]byte` per secret, zeroed on every exit path; nothing converted to `string`; no key in a log, error or ledger record (tested). A same-uid reader of process memory is S3 anyway |
| S12 | Key material reaching logs, errors, the ledger or a Check | — | Errors name files, the service, account and public recipient only. `execx` argv redaction and `ExitError.Summary()` stay as the second line. Tested |
| S13 | A silent fallback to another key source | — | Fixed: no such code path; each condition in the failure table is tested |
| S14 | Signing oracle: whoever can run kiln as the box user can have it sign anything with that key | Part of S3 | As S3 |

## Alternatives considered

- **A gitignored plain key file in the checkout.** Rejected by the owner:
  builds run in the checkout.
- **`k8s://` with a narrower RBAC role.** Still a production credential on a
  CI box. The owner's rule is about who touches production, not how much.
- **A KMS (`awskms://`, `hashivault://`).** Moves the problem to a cloud
  credential on the box. Under S3 the box can sign through it, so it gains
  nothing here.
- **Running `sops decrypt` as a child.** Hands the identity to a child (S5).
  kiln keeps the SOPS format but not the binary.

## Consequences

- Box units drop `KUBECONFIG`, and `KILN_COSIGN_KEY` changes to `sops://`. Each
  repository gets a PR with its encrypted key and public key.
- kiln gains a dependency on `filippo.io/age`. Since #272 it makes and
  encrypts to post-quantum hybrid recipients only (age 1.4 deprecates
  X25519); it still opens a classic file, with a warning, so a box keeps
  signing until its key is rotated.
- **No release, tag, cask or box rollout until S3 is fixed or accepted by the
  owner.** The kiln PRs implementing this ADR can merge. They change nothing
  on a box until its unit is switched.

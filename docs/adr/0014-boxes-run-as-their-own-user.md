# ADR 0014: Boxes run as their own user

- Status: proposed (2026-12-17)
- Deciders: owner
- Issue: #227. Follows #181 (ADR 0013, open as #225). Bears on ADR 0012 S3
  (open as #183) and threat-model B2-I2.

## Context

A box is `kiln watch` under a launchd LaunchAgent, or a systemd user unit,
of the operator's own account. Every process a box starts therefore has the
operator's uid and HOME. On Linux, Landlock keeps a run without secrets off
the home directory (threat model B2-I2). On macOS nothing does: a fork's
gate can read `~/.kube`, `~/.aws`, `~/.config/gcloud`, `~/.azure`, `~/.ssh`,
`~/.config/gh` and the login keychain. Through those it can mint cluster
access (`aws eks update-kubeconfig`, `gcloud container clusters
get-credentials`, `az aks get-credentials`), or simply run `env -u KUBECONFIG
kubectl`. ADR 0013 pins `KUBECONFIG`, which stops an accidental fallback.
It cannot stop a run that names the file itself. On the dogfood machine the
default kube context is production, and only RollOps may touch production.

The issue lists three options. Option 3, keeping production credentials off
any account that hosts boxes, is an operational rule kiln cannot enforce.
The choice is between option 1 and option 2.

## Decision

**Each box runs as a dedicated, unprivileged system user, `_kiln` by
default, with its own HOME. The operator's home directory is closed to that
user (mode 0700).** Files are protected by the kernel's ownership checks,
not by an environment variable or a profile kiln has to keep complete.

### How it runs

- **macOS: a LaunchDaemon with `UserName`**, at
  `/Library/LaunchDaemons/de.klarlabs.kiln.<name>.plist`, owned by
  root:wheel, mode 0644, bootstrapped into the `system` domain. A per-user
  LaunchAgent for `_kiln` would need a `gui/<uid>` session, and a service
  account never logs in. A `user/<uid>` background domain exists but is not
  set up again at boot without a login. A daemon with `UserName`,
  `GroupName` and an explicit `HOME` starts at boot with no session, which
  is how a box should run. The plist carries the same `PATH` and kiln
  settings as before (with #225, also `KUBECONFIG=/dev/null`). The plist
  holds references only (B6-I1), so 0644 is acceptable, and it lets the
  operator and `kiln doctor` read it.
- **Linux: a system unit** `/etc/systemd/system/de.klarlabs.kiln.<name>.service`
  plus `.timer`, with `User=`/`Group=`, `ProtectHome=yes` (hides `/home`,
  `/root` and `/run/user` from the box entirely), `PrivateTmp=yes` and
  `NoNewPrivileges=yes`. The box's own home is under `/var/lib`, outside
  what `ProtectHome` hides. Landlock still confines runs without secrets
  inside that.

### What the box user needs, and how it gets it

| Need | How |
|---|---|
| The repository checkout | Copied (`ditto`, or `cp -a` on Linux) to `<box home>/boxes/<name>` and chowned to the box user. The operator's clone under their home is not used, because the box user cannot reach it, and it is never deleted. The ledger in `.kiln/` comes along. |
| Git credentials | The GitHub App (`KILN_GITHUB_APP_ID`, `KILN_GITHUB_APP_KEY_FILE`), as #193 already uses for the proof push. A key file under the operator's home is installed, mode 0600, into `<box home>/.config/kiln/`. `kiln login`'s keychain token is the operator's and is not carried: a daemon has no unlocked login keychain. |
| Signing identity | A key file referenced by `KILN_COSIGN_KEY`, the signing config and the trusted root are copied the same way when they sit under the operator's home. A KMS or `k8s://` reference is unchanged. For ADR 0012's age identity, a daemon cannot use the login keychain (no session unlocks it, and the measured dialog would hang it). It needs a 0600 file in the box home, or a dedicated keychain. Either is equivalent under S3 (see below). |
| Warden's signing key | The box user gets its own warden key store in its home. Its public key must be added to `KILN_TRUSTED_KEYS`. Proofs signed by the operator's warden key stay valid for as long as that key stays pinned. |
| Docker | **Not the operator's Docker Desktop.** Docker Desktop shares `/Users` into its VM as the operator, so any container the box starts could mount `-v /Users/<operator>/.aws:/x` and undo the whole boundary. The box user needs its own engine, such as colima or Lima started as `_kiln` (the VM #167 already chose), with `DOCKER_HOST` set to its socket. On Linux, membership of the `docker` group is root-equivalent; rootless docker for the box user is the equivalent there. |
| Toolchain | `PATH` is carried as before, minus every entry under the operator's home (`~/go/bin`, `~/.cargo/bin`, …), which the box user can no longer reach. Install prints each dropped entry. Tools live in `/opt/homebrew`, `/usr/local` or the box home. The kiln binary itself must be outside the operator's home, and install refuses one that is not. |
| Build slots and caches | `os.UserCacheDir()` is the box user's, so the slot directory, Go cache and tool-guard records move with it. Boxes coordinate through the slot directory, so migrate all boxes of a machine together. During a partial migration, set `KILN_SLOT_DIR` to a directory both users can write. |

### Ownership and permissions

| Path | Owner | Mode |
|---|---|---|
| Operator home | operator | **0700** (macOS default is 0750 with group `staff`, and new users are in `staff`) |
| Box home, `boxes/`, each checkout | `_kiln:_kiln` | 0750, readable by group `_kiln` |
| `<box home>/.config/kiln/*` (App key, key files) | `_kiln:_kiln` | 0600 |
| `.kiln/box.log` | `_kiln:_kiln` | 0640 |
| LaunchDaemon plist / system unit | `root:wheel` (`root:root`) | 0644 |

The box user has no login shell (`/usr/bin/false`, or `nologin` on Linux),
no password (`*`), and is hidden (macOS uid in 400–499 with `IsHidden`).
It is not an administrator.

### How the operator still reads logs and status

The operator is added to the `_kiln` group. Group read on the box home and
checkouts lets `kiln box log` and `kiln status --dir <checkout>` work
without sudo. `kiln box list` also lists boxes from `/Library/LaunchDaemons`
(and `/etc/systemd/system`), and shows which user each runs as. The
operator can read what the box writes. The box cannot read anything of the
operator's.

### What stays shared

Everything outside the two homes: `/opt/homebrew` and the toolchain (read and
execute only), the network, the CPU and the system load the admission gate
measures. The GitHub App installation and its repositories stay shared too.
The App key is copied, not split, so a run with the box's secrets can use
it, exactly as before. **The box user's own secrets are shared by every box
and every run of that user**, which is S3 below.

### Migration

`kiln box install --user _kiln` never changes the machine. It writes a
shell script for the owner to review and run with `sudo` (or prints it),
for the box in the current directory. Run as root, the script:

1. Creates the group and user if missing: a free id in 400–499, no shell,
   no password, hidden.
2. Creates the box home (0750), and adds the operator to the box group.
3. Closes the operator's home (`chmod 700`).
4. **Checks the boundary as the box user**: `sudo -u _kiln test -e` on the
   operator's `.kube`, `.aws`, `.config/gcloud`, `.azure`, `.ssh`,
   `.config/gh` and `Library/Keychains`, and that the home itself cannot be
   listed. If anything is reachable it stops here, and the box keeps
   running as the operator, unchanged.
5. Stops the operator's LaunchAgent for this box and moves its plist aside
   to `*.migrated` (nothing is deleted).
6. Copies the checkout to the box home, unless already there, chowns it,
   and prunes worktree records that point at the old location.
7. Installs the credential files the box references from under the
   operator's home.
8. Writes and bootstraps the LaunchDaemon.

Afterwards `sudo -H -u _kiln kiln doctor --dir <checkout>` checks the same
boundary from the box user's side. The script is idempotent: a second box reuses the user. Rolling back means
booting out the daemon and moving the `*.migrated` plist back.

### What doctor reports

- A box whose unit is a LaunchAgent or systemd user unit runs as the
  operator: **warn**, because its untrusted runs share the operator's
  HOME. It names the migration command.
- A daemon box with no `UserName` (root), or the operator's own user:
  **warn**.
- Doctor run as a box user probes every other home under `/Users` (or
  `/home`) for the credential directories above, and warns about each one
  it can reach.

## Considered: the operator's uid with a sandbox profile

Option 2 keeps the operator's uid and runs each untrusted command under
`sandbox-exec` with a profile that denies reads of `$HOME`, plus a throwaway
`HOME`. It is rejected:

- `sandbox-exec` and the SBPL profile language have been deprecated since
  macOS 10.12 and are undocumented. A profile's meaning can change in any
  OS update without notice, and the owner has no way to review that.
- A deny-list has to name every secret. The operator's HOME is not the only
  place a credential lives: the login keychain is reachable over
  `securityd`'s IPC, not a file path, so denying file reads leaves
  `security find-generic-password` open. The same goes for `gh auth token`
  through the keychain, SSH agent sockets, and Docker Desktop, which mounts
  `/Users` into containers *as the operator*, whatever the sandbox said
  about the client. Each needs its own carve-out, and a missing one fails
  open.
- Profiles are inherited by children, but a gate is many tools (warden, go,
  npm, docker). Every tool that legitimately needs a home path (caches,
  `~/.npmrc` written by setup) needs an allowance, and every allowance is a
  hole the next tool can use.
- It protects untrusted runs only. Trusted build steps would still run as
  the operator, with production credentials one `env -u` away. That is the
  #181 finding, and the org rule says no Kiln task may reach production.

A separate uid gets all of this from the kernel: files by ownership,
keychain by session (the box user has none of the operator's), Docker by
which engine the box user can reach. It needs no list of secrets to keep
up to date.

## ADR 0012 S3

S3 is "builds and signing share a uid, so any build step can obtain the
signing identity". A box user changes **whose** uid that is, not whether
builds share it:

- **Cleared:** the operator's credentials and login keychain are out of
  reach of every box process at every trust level. So is the production
  kube context. The keychain-dialog problem measured for S3 disappears,
  since a daemon uses a 0600 file or a dedicated keychain, not the
  operator's login keychain.
- **Not cleared:** every build step of every trust level still runs as
  `_kiln`, which holds the age identity and through it every repository key
  the box signs for. An approved fork's step can read the identity file, or
  run kiln as `_kiln` with a crafted environment (S14).

S3 closes only when signing runs under a uid that no build step runs under.
That means S3 option (b), a dedicated signer user reached over a socket
that checks the warden note before signing, or option (a), every build step
in the Lima VM. A box user is the prerequisite for either: the signer must
not be the operator either. ADR 0012 S3 should record this as **narrowed,
still blocking**, not cleared.

## Consequences

- The operator's account can keep production credentials. Kiln's boxes,
  trusted or not, cannot reach them. This meets #227 and the org rule for
  files and the keychain, provided no box uses the operator's Docker
  Desktop.
- Migrating needs root once per machine. That is a reviewable script run
  by the owner, never kiln calling `sudo`.
- `chmod 700` on the operator's home ends guest access to `~/Public` and
  `~/Sites`.
- Proofs: the box user's warden key must be pinned before trusted skips
  resume (ADR 0008). Until then the box re-proves.
- Linux boxes gain `ProtectHome=yes`, which is stronger than Landlock's
  home rule because it covers trusted runs too.
- Not changed by this ADR: S3 (above), the shared clone between trust
  levels (#141), and the docker socket from a gate (B2-E2), which now gives
  the box user's engine rather than the operator's.

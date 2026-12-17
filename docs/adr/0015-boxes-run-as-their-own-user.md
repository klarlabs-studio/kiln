# ADR 0015: Boxes run as their own user

- Status: proposed (2026-12-17)
- Deciders: owner
- Issue: #227. Follows #181 (ADR 0013). Narrows ADR 0012 S3, and covers
  threat-model B2-I3.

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
  is how a box should run. The plist carries the installed box's own
  `PATH`, command (`watch` or `poll`), interval and kiln settings, read from
  its existing LaunchAgent, not from the migrating shell (with #225, also
  `KUBECONFIG=/dev/null`). The plist holds references only (B6-I1), so 0644
  is acceptable, and it lets the operator and `kiln doctor` read it.
- **No `StandardOutPath`.** launchd and systemd may open a unit's output
  file as root, and the log lives in the box user's checkout, where a
  fork's run can replace `.kiln/box.log` with a symlink to `/etc/sudoers`.
  The unit names the log in `KILN_BOX_LOG` instead. kiln opens it itself,
  as the box user, with `O_NOFOLLOW`, refusing anything but a regular file,
  and points its stdout and stderr at it. Rotation is unchanged.
- **Linux: a system unit** `/etc/systemd/system/de.klarlabs.kiln.<name>.service`
  plus `.timer`, with `User=`/`Group=`, `ProtectHome=yes` (hides `/home`,
  `/root` and `/run/user` from the box entirely), `PrivateTmp=yes` and
  `NoNewPrivileges=yes`. The box's own home is under `/var/lib`, outside
  what `ProtectHome` hides. Landlock still confines runs without secrets
  inside that.

### What the box user needs, and how it gets it

| Need | How |
|---|---|
| The repository checkout | Copied to `<box home>/boxes/<name>`: `tar` reads it as the operator and `tar` writes it as the box user, so the copy is the box user's from the start and nothing is chowned. The operator's clone under their home is not used, because the box user cannot reach it, and it is never changed or deleted. The ledger in `.kiln/` comes along. |
| Git credentials | The GitHub App (`KILN_GITHUB_APP_ID`, `KILN_GITHUB_APP_KEY_FILE`), as #193 already uses for the proof push. A key file under the operator's home is installed, mode 0600, into `<box home>/.config/kiln/<box>/`. A file in one of the operator's credential directories (step 4's list), directly or through a symlink, or any copy of `~/.kube/config`, is **refused**, by kiln and again by the script: those are what the box user must never get. The same rule covers a kubeconfig the box opted into (ADR 0013), which moves as one file named by both `KUBECONFIG` and `KILN_KUBECONFIG`. `kiln login`'s keychain token is the operator's and is not carried: a daemon has no unlocked login keychain. |
| Signing identity | A key file referenced by `KILN_COSIGN_KEY`, the signing config and the trusted root are copied the same way when they sit under the operator's home. A KMS or `k8s://` reference is unchanged. For ADR 0012's age identity, a daemon cannot use the login keychain (no session unlocks it, and the measured dialog would hang it). It needs a 0600 file in the box home, or a dedicated keychain. Either is equivalent under S3 (see below). |
| Warden's signing key | The box user gets its own warden key store in its home. Its public key must be added to `KILN_TRUSTED_KEYS`. Proofs signed by the operator's warden key stay valid for as long as that key stays pinned. |
| Docker | **Not the operator's Docker Desktop.** Docker Desktop shares `/Users` into its VM as the operator, so any container the box starts could mount `-v /Users/<operator>/.aws:/x` and undo the whole boundary. The box user needs its own engine, such as colima or Lima started as `_kiln` (the VM #167 already chose), with `DOCKER_HOST` set to its socket. On Linux, membership of the `docker` group is root-equivalent; rootless docker for the box user is the equivalent there. |
| Toolchain | `PATH` is carried as before, minus every entry under the operator's home (`~/go/bin`, `~/.cargo/bin`, …), which the box user can no longer reach. Install prints each dropped entry. Tools live in `/opt/homebrew`, `/usr/local` or the box home. The kiln binary itself must be outside the operator's home, and install refuses one that is not. |
| Build slots and caches | `os.UserCacheDir()` is the box user's, so the slot directory, Go cache and tool-guard records move with it. Boxes coordinate through the slot directory, so migrate all boxes of a machine together. During a partial migration, set `KILN_SLOT_DIR` to a directory both users can write. |

### Ownership and permissions

| Path | Owner | Mode |
|---|---|---|
| Operator home | operator | **0700** (macOS default is 0750 with group `staff`, and new users are in `staff`). Before root changes it, the script checks that it is the operator account's home (`NFSHomeDirectory`, `getent` on Linux) and owned by the operator's uid. It records the full mode it found, setgid and sticky bits included (0755 with an ACL on the dogfood machine), and on any failure puts that mode back. A change someone else makes to the home during the run is not undone. An ACL is left as it is: `chmod` with a number keeps it, and the boundary check measures the effect, ACL included |
| Box home, `boxes/`, each checkout | `_kiln:_kiln` | 0750, readable by group `_kiln` |
| `<box home>/.config/kiln/*` (App key, key files) | `_kiln:_kiln` | 0600 |
| `.kiln/box.log` | `_kiln:_kiln`, created by kiln as `_kiln` | 0640 |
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

Everything outside the two homes: the network, the CPU, the system load the
admission gate measures, and the toolchain. The GitHub App installation and
its repositories stay shared too. The App key is copied, not split, so a run
with the box's secrets can use it, exactly as before. **The box user's own
secrets are shared by every box and every run of that user**, which is S3
below.

**Shared tool paths.** `/opt/homebrew/bin`, and kiln itself at
`/opt/homebrew/bin/kiln`, are owned and writable by the operator, and they
are in the daemon's `PATH`. While any box still runs as the operator, a fork
of that box can replace a tool the box user runs next, which hands it the
box user's secrets (the box user's S3, not the operator's credentials). That
risk ends when every box on the machine has moved, or when the tools the
box user runs are root-owned. The script warns about every directory in the
daemon's `PATH` the operator can write. Doctor warns about one owned by
another account while boxes still run as the operator.

### Migration

`kiln box install --user _kiln` never changes the machine, not even the
operator's clone. It reads the box's installed unit, so a `poll` box stays
`poll`; `--every` and `--branches-only` given on the command line replace
the unit's, and say so. The program the unit runs must be a clean absolute
path of plain characters (`[A-Za-z0-9._/-]`), because it is read from a unit
the operator's account can write: on Linux `ExecStart=+/tmp/evil` would run
as root whatever `User=` says. kiln writes a shell script; the owner copies
it where only root can write (`sudo install -m 600 -o root … /var/root/`),
reviews that copy and runs it with `sudo /bin/sh`, so that nothing running
as the operator can change it between review and run. The script fixes `PATH` to the system directories
and names every command absolutely, because the operator's `PATH` holds
directories a fork running as the operator can write. Root changes only the
box user's record, the box home directory itself (after refusing a symlink,
with `chown -h`), the operator's home mode and the new unit. Everything
inside the box home is done as the box user, and everything inside the
operator's home as the operator, so a planted symlink reaches only what its
planter could reach anyway. In order:

1. Creates the group and user if missing: a free id in 400–499, no shell,
   no password, hidden. An existing user must already have that uid range,
   shell, home and its own primary group, and must not be in `admin` or
   `wheel` (on Linux: not uid 0, and in none of `sudo`, `wheel`, `admin`,
   `docker`, `lxd`, `disk`); an existing group without the user stops the
   script. Neither is ever changed.
2. Creates the box home (0750), after checking that every directory above
   it, up to `/`, is root's, not a symlink and not writable by others, and
   adds the operator to the box group.
3. Checks that the operator's home is that account's and owned by it,
   records its mode, then closes it (`chmod 700`).
4. **Checks the boundary as the box user**: `test -e` on the operator's
   `.kube`, `.aws`, `.config/gcloud`, `.azure`, `.ssh`, `.config/gh` and
   `Library/Keychains`, and that the home itself cannot be listed.
5. Copies the credential files the box refers to from the operator's home:
   read as the operator (a symlink is refused, and so is a file in a
   credential directory or a copy of `~/.kube/config`), written by the box
   user to
   `<box home>/.config/kiln/<box>/<variable>-<name>`, so two files with the
   same name never collide.
6. Copies the checkout, read as the operator (`tar`) and written as the box
   user into `<dest>.partial`. setuid and setgid bits are removed and
   checked for, a symlink under `.kiln` is refused, worktree records are
   pruned, the remote moves to HTTPS, and a `.kiln/migrated-from` marker is
   written. Only then is it moved into place. An existing destination whose
   marker does not name this checkout, or a leftover `.partial`, stops the
   script.
7. Writes the new unit (checked with `plutil -lint`) without loading it. An
   existing unit or a symlink there stops the script.
8. **Preflight**. It refuses without `KILN_GITHUB_APP_ID` and a key the box
   user can read (a daemon has no login keychain for `kiln login`'s token),
   without a Docker socket the box user can write (`test -S` and `test -w`
   as the box user; unless `--without-docker`; a `tcp://` `DOCKER_HOST` is
   only warned about, since a socket test cannot check it),
   or without a kiln binary it can run. It warns about the warden key, the
   build slots of boxes that still run as the operator, and tool directories
   the operator can write.
9. **Cut over, last**: moves the LaunchAgent plist out of
   `~/Library/LaunchAgents` to `~/Library/kiln-migrated/<label>.plist.migrated-<time>`
   (never over an existing one), so launchd can never load it again. It
   then boots the agent out while holding the box's repository lock
   (`.kiln/lock`) as the operator, so a tick in flight finishes first and
   none starts meanwhile, and bootstraps the daemon. On Linux it stops the
   timer, waits for the lock, and disables it; the units move to
   `~/.config/kiln-migrated/`.

An `EXIT` trap puts back what changed on any failure: it boots out and
moves the new unit to `/Library/kiln-migrated/` (`/etc/kiln-migrated/`),
moves the old plist back and bootstraps it, and restores the home's
recorded mode. The box user and its home stay, since they hold
nothing of the operator's. The script ends by printing the rollback commands
for later use. Afterwards `sudo -H -u _kiln kiln doctor --dir <checkout>`
checks the boundary from the box user's side. A second box reuses the user.
`kiln box uninstall` on a migrated box prints the root commands that move
its unit to `/Library/kiln-migrated/` (`/etc/kiln-migrated/`), and runs none
of them. No renamed unit is ever left where launchd or systemd loads units.

### What doctor reports

- A box whose unit is a LaunchAgent or systemd user unit runs as the
  operator: **warn**, because its untrusted runs share the operator's
  HOME. It names the migration command.
- A daemon box that runs as root (no `UserName`, or `root`), or as any
  login account, including the operator, whatever its HOME holds (uid
  ≥ 500 on macOS, ≥ 1000 on Linux): **warn**.
- A daemon box's tool directory owned by another account, while boxes still
  run as the operator: **warn**.
- Doctor run as a box user probes every other directory under `/Users`
  (or `/home`), `/Users/Shared` included, for the credential directories
  above, and warns about each one it can reach.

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

- **Cleared, with conditions:** the credentials *inside the operator's
  closed home*, and the operator's login keychain, are out of reach of every
  process of a migrated box, at every trust level. So is the production kube
  context when it lives in `~/.kube`. This holds only if the box user does
  not use the operator's Docker Desktop (which mounts `/Users` into
  containers as the operator), and only for credentials in that home: a
  credential the operator keeps elsewhere world-readable, or in
  `/Users/Shared`, is not covered, and doctor's probe looks for it. While
  some boxes still run as the operator, their forks can replace tools in
  operator-writable `PATH` directories that the box user runs (see *Shared
  tool paths*). The keychain-dialog problem measured for S3 disappears,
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
not be the operator either. ADR 0012 S3 records this as **narrowed, still
blocking**, not cleared.

## Consequences

- Once every box on a machine has moved, the operator's account can keep
  production credentials in its home and keychain, and Kiln's boxes,
  trusted or not, cannot read them. That meets #227 and the org rule,
  under the conditions above: no box on the operator's Docker Desktop, and
  no credentials outside the closed home. Part-way through a migration it
  does not fully hold yet.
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

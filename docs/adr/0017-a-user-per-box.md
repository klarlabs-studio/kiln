# ADR 0017: A user per box (amends ADR 0015)

- Status: **Proposed** (2026-12-20). A draft for the owner's decision. Nothing below is implemented or decided.
- Deciders: owner
- Issue: #262, part 2 ("one uid for several boxes"), with the residuals #258 (#237) left to it. It amends [ADR 0015](0015-boxes-run-as-their-own-user.md).

## Context

ADR 0015 moves boxes off the operator's account, to one dedicated system user, `_kiln` by default, that every box of a machine shares. That closes the operator's home and keychain to every box. It leaves the boxes open to **each other**: every box's runs, trusted or not, have the same uid, and the kernel checks nothing between them.

What that shared uid allows today, found in the reviews of #258 and #262:

| # | What a run of box A can do to box B | Kind | Where it was recorded |
|---|---|---|---|
| 1 | Rewrite B's clone (`.git/config`, hooks, refs, `.kiln/state.json`) **and** B's guard baselines under the shared `~/Library/Caches/kiln/{gitguard,toolguard}` together. B's next trusted run compares the rewritten file with the rewritten hash and sees nothing. | integrity | #262 comment (2026-12-19) |
| 2 | Rewrite B's run ledger, which the tree key now reads as the last tip seen on a ref (#276). The first-parent bound keeps that a hint, but a sibling can still under-count B's multi-commit pushes (threat model B2-T7). | integrity (bounded) | #276 |
| 3 | Read B's age identity file, and with it decrypt B's repository signing key (ADR 0012). S3 is "every build step shares the signer's uid": with one `_kiln`, every *box's* build step shares *every* box's signer. | confidentiality | ADR 0015 "ADR 0012 S3" |
| 4 | Have its leftovers swept by B, or sweep B's: the #237 sweep stops every process of the uid that started during A's untrusted run, including B's build daemon or its kiln. | availability | #262 part 2 |
| 5 | Delete or keep the sweep record, so a crashed A's record makes the next trusted start sweep all siblings once (a kiln killed without a reboot). | availability | #262 comment (2026-12-19) |
| 6 | Start a container on the shared engine that bind-mounts B's clone or caches. | integrity | #262 part 1 |

Rows 1, 3 and 6 are the ones that matter. Rows 4 and 5 cost builds, not trust.

## Options

### A. Keep one `_kiln` per machine (ADR 0015 as written)

- **Costs:** nothing more.
- **Closes:** nothing above.
- **Mitigations short of a uid:** per-box subdirectories for the guard records (rows 1 and 2) don't help, because the same uid writes all of them. A root-owned baseline store would need a privileged helper, which ADR 0015 rules out ("never kiln calling `sudo`").

### B. A user per box, each with its own engine (proposed)

`kiln box install --user _kiln-<box>` per box; it already takes any user name. Every box gets its own uid, home, cache directory, guard and sweep records, ledger, age identity file, warden key and, where the box uses docker, its own colima or Lima engine, started as that user.

- **Closes rows 1–6 between boxes.** Each box's files are `_kiln-<box>:_kiln-<box>` 0750 (0600 for keys), so another box's runs fail the kernel's ownership checks. That covers its clone, ledger, baselines, records and identity. The engine's VM reaches host files as the user who started it, so a container of A's engine can't mount B's home either. A sweep stops only its own uid's processes, so rows 4 and 5 go.
- **Narrows ADR 0012 S3** from "every box's build steps share every box's signer" to "a box's build steps share its own signer". That's what ADR 0015 promised for the operator, now applied between boxes. S3 itself, a build step and the signer under one uid, stays as ADR 0015 records it.
- **Costs:**
  - **One VM per box that uses docker.** The dogfood inventory ([signing-migration](../signing-migration.md#inventory-read-from-the-units-and-pipelines-on-2026-12-13)) has about fifteen boxes. At least the six that publish images need an engine, plus any whose gate starts service containers. At colima's defaults (2 CPUs, 2 GiB, per `colima start`) that's 12 GiB or more of reserved memory before any build runs, and N VMs booting at login. Measure on the machine before deciding: a smaller VM per box may do.
  - **Cold caches.** Each box has its own Go build cache and dependency caches (`os.UserCacheDir()` is per user). The machine already ran out of disk once at 5 GiB free (CLI test failures during #268). `KILN_GOCACHE_MAX_SIZE` (default 10 GiB) applies per box, so N boxes may hold N times that. Set a lower per-box cap, or share a read-only module cache owned by root.
  - **Build slots across users.** The default slot directory is per user, so boxes would stop sharing the machine's slots. This needs one `KILN_SLOT_DIR` that every box user can write: a directory owned by a `_kiln` group that every box user joins, mode 2770. A box can then hold or starve slots, which is availability only, as today. Install has to set it for every box; doctor already warns about boxes taking slots from different directories.
  - **Keys to pin.** One warden key per box user, so `KILN_TRUSTED_KEYS` lists N keys (or each box pins only its own). One age identity per box is already ADR 0012's model (`keychain:<box>`). As a file, it now sits in that box's home.
  - **The operator joins N groups** (`_kiln-<box>`) to read logs without sudo. macOS resolves group membership dynamically, but tools that read a fixed list of 16 groups (NFS, some `id`/`getgroups` callers) won't see all of them. Group-read of every box is a convenience; `sudo -u _kiln-<box> kiln box log` works without it.
  - **uid space:** hidden ids 400–499 leave room for 100 boxes, minus other services' users.
  - **Migration**, once per box (below), each with its own root script run.

### C. A user per box, one shared engine

As B, but one engine started by a dedicated `_kiln-engine` user whose socket the box users' group can write.

- **Costs:** one VM, not N.
- **Reopens row 6, and more:** the engine reads and writes host files as `_kiln-engine`, which needs every box's clone to bind-mount builds. So a container any box starts can mount every box's clone, records and keys. That gives back rows 1, 3 and 6 through docker, for every box that can reach the socket. Docker socket access is root-equivalent on its VM, and group-writable access to it is shared by every box. **Not recommended.**

### D. B, and no docker socket for runs without secrets

B plus #262 part 1 option (b): a run without secrets can't reach the engine's socket on macOS (a Seatbelt deny on the socket path, as Landlock confines paths on Linux).

- **Closes, additionally:** a fork's container on the box's *own* engine (#262 part 1) — writes to the box's own caches, and a container still running during a trusted run.
- **Costs:** as B, plus any gate that needs docker for a fork's run fails; those runs need secrets-free alternatives. Seatbelt is the deprecated `sandbox-exec` ADR 0015 rejected for *home* confinement; here it denies one path, a narrower use, but the same "undocumented, may change" caveat applies.

## Proposal

**B now, D as a follow-up decision.** B is `kiln box install --user _kiln-<box>` run per box, with a few changes:
- install creates a shared slot group and directory and sets `KILN_SLOT_DIR` for every box;
- it suggests `_kiln-<box>` where it now suggests `_kiln`;
- doctor warns about two boxes sharing one box user, naming this ADR;
- `--without-docker` stays for boxes that use none, so they cost no VM.

D is its own change to how untrusted runs reach docker, and should wait until B's cost is measured.

## What it does not close

- **Within one box**, its untrusted and trusted runs still share a uid. A fork's run can rewrite that box's own clone and baselines together (row 1 within the box), read its own identity (S3), and start containers on its own engine (#262 part 1). #258's kept hashes and the sweep cover what they cover today. The structural fix is still S3's: untrusted runs in a VM, or the signer under a uid no build step runs as.
- **Boxes still running as the operator** (ADR 0015 not applied) get none of this. Doctor already warns about them.
- **Shared tools:** `/opt/homebrew/bin` and other operator-writable `PATH` directories (ADR 0015 "Shared tool paths").

## Migration (if accepted)

Per box, in any order once the slot directory exists:
1. The owner runs the reviewed root script from `kiln box install --user _kiln-<box> --dir <checkout>`, which creates the user and home, copies the checkout and keys, and cuts over (ADR 0015 steps 1–9).
2. Start that box's engine as `_kiln-<box>` (colima or Lima), then reinstall to pin it (`KILN_DOCKER_ENGINE`, #262/#270).
3. Pin the box's new warden key in `KILN_TRUSTED_KEYS` (until then the box re-proves, ADR 0008).
4. For a signing box, move its key to the box's new post-quantum identity (`kiln signing identity --box <box>`, then `kiln signing reencrypt`; [signing-key-rotation](../signing-key-rotation.md)). Re-encryption is enough only if no other box ran untrusted code while the shared `_kiln` held this box's identity. Otherwise row 3 means the key may have been read, and the key is rotated instead (the runbook's steps 1–7).

5. Delete the box's files from the old `_kiln` home once it runs. This is owner-confirmed, since it deletes the old identity copy.

## Questions for the owner

1. B's VM cost: is one engine per docker-using box acceptable, measured on the machine first?
2. Per-box cache caps, or a shared read-only module cache?
3. Pin every box's warden key everywhere, or each box only its own?
4. Row 3's history (migration step 4): re-encrypt, or rotate?
5. D: pursue as a follow-up, or accept fork runs reaching their own box's engine?

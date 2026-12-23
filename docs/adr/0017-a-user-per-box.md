# ADR 0017: A user per box (amends ADR 0015)

- Status: **Accepted** (2026-12-20): option C, with the owner's answers under *Decision*. Nothing is applied to any box yet: the migration runs step by step with the owner.
- Deciders: owner
- Issues: closes, once every box has moved: **#237** (escaped processes), **#262** (one uid for several boxes, and containers across boxes), and **#279's shared-uid part** (another box rewriting this box's run ledger). It amends [ADR 0015](0015-boxes-run-as-their-own-user.md), which proposed one shared `_kiln` user, and narrows ADR 0012 S3.

## Context: where the boxes are today

Read on this machine on 2026-12-20, read-only (`~/Library/LaunchAgents`, `launchctl list`, `docker context ls`). Only which settings are present was read, no values.

- **16 kiln LaunchAgents are loaded, all in `gui/501`, the operator's account.** The owner counts 17; the seventeenth is not a loaded `de.klarlabs.kiln.*` agent and needs naming before migration. No box runs as its own user: ADR 0015 was never applied.
  - armada, commerce-service, devatlas, dispatch, episteme-api, kraftsport-coach, lexora, netrun, nexa, nox-intelligence, pet-medical, rollops-studio, senat-os, skene, tokenops-team and vorhut.
- **The #237 sweep is off on all of them.** procsweep sweeps only a uid below 500 (`procsweep.go` `firstLoginUID`), because sweeping a login account would kill the operator's own apps. So a process that leaves its group outlives every untrusted run on every box. It can rewrite the clone after the git guard finished, and the next trusted run starts as if clean (#237). #258's kept hashes catch writes to watched git files and `PATH`, nothing else.
- **Every box uses the operator's Docker Desktop.** Each unit sets `DOCKER_HOST` empty, so docker takes the operator's current context, `desktop-linux`. Docker Desktop shares `/Users` into its VM as the operator, so a container any run starts can mount the operator's home (ADR 0015, threat model B2-E2). None of the units holds a `KILN_DOCKER_ENGINE` record, so all predate #268, and doctor flags them (#270).
- **8 boxes sign with the cluster key** (`KILN_COSIGN_KEY=k8s://…`): armada, dispatch, kraftsport-coach, nox-intelligence, pet-medical, skene, tokenops-team and vorhut. That is the [signing migration](../signing-migration.md)'s inventory, still gated.
- **No box has a GitHub App** (`KILN_GITHUB_APP_ID` unset). Git and the API go through the operator's token and credentials, which a daemon without a login keychain cannot use.
- **pet-medical** runs `~/.local/bin/kiln-box`, a wrapper, not kiln itself.

Every box, every run, trusted or not, and the operator's own apps therefore share one uid. That is worse than the situation ADR 0015 set out to fix: ADR 0015 at least separated the operator from the boxes.

## What a shared uid allows

| # | What a run of one box can do | Kind | Recorded in |
|---|---|---|---|
| 1 | Leave a process outside its group that rewrites the clone after the guard finished. No sweep runs at uid 501. | integrity | #237 |
| 2 | Rewrite another box's clone (`.git/config`, hooks, refs) **and** its guard baselines under the shared `~/Library/Caches/kiln/{gitguard,toolguard}` together. The other box's next trusted run sees nothing. | integrity | #262 (2026-12-19) |
| 3 | Rewrite a box's run ledger (`.kiln/state.json`), which the tree key reads as the last tip seen on a ref. That can lower a push base to the first parent and under-count a multi-commit push (threat model B2-T7). | integrity (bounded) | #279 |
| 4 | Read the operator's home: `~/.kube` (whose default context is production), `~/.aws`, `~/.ssh`, `~/.config/gh`, the login keychain, and every box's signing material. | confidentiality | ADR 0015, #227 |
| 5 | Mount any of that into a container on Docker Desktop, or another box's clone. | integrity, confidentiality | #262 part 1, B2-E2 |
| 6 | Once a sweep exists: stop another box's processes, or keep a crashed box's sweep record so the next start sweeps the siblings. | availability | #262 part 2 |

## Options

### A. Stay on the operator's account

- **Costs:** nothing.
- **Closes:** nothing. #237 stays live on every box.

### B. One shared `_kiln` user (ADR 0015 as written)

- **Closes:** rows 1 (the sweep turns on), 4, and 5 for the operator's home, provided `_kiln` has its own engine.
- **Leaves:** rows 2, 3 and 6 between boxes. Every box's build steps share every box's signing identity.
- **Costs:** one engine, one migration script per box, one user.

### C. A user per box, each with its own engine (proposed)

`kiln box install --user _kiln-<box>`, which already accepts any user name, run once per box. Each box gets its own uid (400–499), home, caches, guard and sweep records, ledger, warden key and signing identity, and its own colima or Lima engine started as that user if it uses docker.

- **Closes rows 1–6:**
  - The sweep turns on (uid < 500) and stops only that box's processes, so it can't hit a sibling.
  - Every box's files are owned by its own user, mode 0750 (0600 for keys), so another box's runs fail the kernel's checks on its clone, ledger, baselines, records and identity.
  - An engine reaches host files as the user who started it, so a container of one box's engine can't mount another box's home or the operator's.
- **Narrows ADR 0012 S3** from "every build step shares every box's signer" to "a box's build steps share its own signer". S3 itself remains (below).
- **Costs:** see *Cost*.

### D. A user per box, one shared engine

As C, but one engine run by a `_kiln-engine` user whose socket every box user's group can write.

- **Costs:** one VM.
- **Reopens rows 2, 4 and 5 through docker:** that engine must read every box's clone to bind-mount builds, so any box's container reaches every box. **Not recommended.**

### E. C, plus no docker socket for runs without secrets

C plus #262 part 1 option (b): on macOS, a run without secrets can't reach its engine's socket.

- **Closes, additionally:** a fork's container on its *own* box's engine.
- **Costs:** fork runs that need docker fail. It uses Seatbelt for one path (the caveat ADR 0015 raised).
- **Recommendation:** decide after C, once its cost is measured.

## Decision

**C, box by box, in the waves below; E decided after C is measured.** The owner's answers (2026-12-20, on #280):

1. **C, not B.** A user per box, each with its own engine.
2. **Engines:** one per box that uses docker, sized after measuring wave 1.
3. **Caches:** a shared, root-owned, read-only module cache, and per-box build caches with a cap.
4. **Warden keys:** each box pins only its own (`KILN_TRUSTED_KEYS` in its unit).
5. **The seventeenth box** is still to be named. It is checked before any migration starts.
6. **E** is decided after C is measured.

The migration itself (a kiln release, the GitHub App, each box's root script) runs step by step with the owner. kiln changes C needs, each its own PR:

1. **Install defaults:** suggest `_kiln-<box>` where `kiln box install --user` and doctor now suggest `_kiln`.
2. **A shared slot directory:** a `_kiln` group every box user joins, a root-owned, sticky 3770 directory with a root-owned `queue` (3770) and root-owned `.seq` and `.turn`, which the install script makes afresh each time as its own temporary entries renamed over the names, never following, chmodding or moving onto a name a box could plant (reviews of #284 and #290), and install sets `KILN_SLOT_DIR` for every box. Boxes on different users must still share the machine's build slots (ADR 0010). Every member of the group can write there, so kiln treats every name in it as planted by another box: it opens names without following links, uses only regular files with one link, and writes, truncates, dates or changes the mode of a file only through that descriptor and only when its own uid or root owns it (review of #284, which found the first version writing through planted links). What a box can still do to another through it changes order and timing, never integrity: it can hold slots or keep its own places, plant its own entries under names the others read (a place with a computed hash or a chosen `due` date, a slot name taken first), or squat a name another box would use next as a link, FIFO or directory, which kiln refuses, costing availability only (#288). Shared holder records say only a pid, a time, a uid and, for a place in line, the commit id it waits for; place names hash the repository and ref with a per-machine salt only root and the `_kiln` group read, which hides them from non-members only: hiding them from other boxes would need a per-box secret or names not derived from the repository, and the URL out of argv. The owner accepted names visible between boxes (2026-12-22, #288; threat model B2-D2).
3. **Doctor:**
   - warns about two boxes sharing one user;
   - warns about a box still at uid ≥ 500, naming #237: "no sweep";
   - reports, per box, whether its engine is its own.
4. **#279:** the ledger's tip-seen record moves to a kiln-owned state directory. C makes it the box user's (row 3 between boxes). Within a box, its own untrusted runs share the uid, so #279's full fix still needs a directory a run can't write (below).

## Cost

| Cost | Size, on this machine | Mitigation |
|---|---|---|
| Engines | One VM per box that uses docker. All 16 units point at Docker Desktop today, but at least the six that publish images (signing-migration inventory) need one; the others' gates must be checked for service containers. At colima's defaults (2 CPUs, 2 GiB each, per `colima start`), six engines reserve 12 GiB; all sixteen, 32 GiB. | Measure the build's peak and size each VM to it. Boxes that use no docker get none (`--without-docker`). |
| Disk | Per-user Go build caches, each capped at `KILN_GOCACHE_MAX_SIZE` (10 GiB default). The machine already ran short at 5 GiB free (December 2026). | **Decided:** a shared, root-owned, read-only module cache, and a per-box build-cache cap. |
| GitHub App | Required: a daemon has no login keychain for `kiln login`'s token, and no box has an App today. | `kiln app create` once, installed on every box's repository; the key is copied 0600 to each box home (ADR 0015). |
| Root | One reviewed script per box, run by the owner with `sudo` (ADR 0015 *Migration*). | The script is generated, reviewed and owner-run; kiln never calls `sudo`. |
| Operator home | Closed to 0700 at the first migration, which ends guest access to `~/Public` and `~/Sites`. | — |
| Keys to pin | One warden key per box user in `KILN_TRUSTED_KEYS`. Until a box's key is pinned, it re-proves (ADR 0008). | **Decided:** each box pins only its own key, in its unit. |
| Groups | The operator joins 16 `_kiln-<box>` groups to read logs without sudo. macOS resolves membership dynamically, but tools that read a fixed list of 16 groups see only some of them. | `sudo -u _kiln-<box> kiln box log` needs no group. |
| uid space | 16 of the 100 hidden ids (400–499). | — |
| Docker Desktop | Stays for the operator; boxes stop using it. | — |

## Migration of the 16 boxes

### Once per machine, before any box moves
1. A kiln release that carries ADR 0015's `box install --user` and this ADR's changes (1–3 above), installed from the cask. Releasing it is the owner's step.
2. A GitHub App for the boxes (`kiln app create`), installed on the 16 repositories.
3. The slot group and directory (change 2), created by the first box's root script.
4. Engine sizing measured on one box (wave 1), before more VMs start.
5. The shared, root-owned, read-only module cache, and each box's build-cache cap.
6. **Open:** name the seventeenth box, and check it before migrating.

### Per box
1. `kiln box install --user _kiln-<box> --dir <checkout>` writes the root script. The owner copies it where only root can write, reviews it, and runs it (ADR 0015 *Migration*, steps 1–9). It:
   - creates the user and home;
   - closes the operator's home;
   - checks the boundary as the box user;
   - copies the checkout (with its ledger), the App key and any key files;
   - writes the LaunchDaemon;
   - moves the LaunchAgent to `~/Library/kiln-migrated/`;
   - cuts over while holding the box's lock.
2. If the box uses docker: start its engine as `_kiln-<box>` (`sudo -u _kiln-<box> colima start …`), then reinstall to pin it (`KILN_DOCKER_ENGINE`, #268).
3. Pin the box's new warden key in its own unit only (`KILN_TRUSTED_KEYS`). The script does it: warden makes the key as the box user, the script pins its fingerprint ahead of the keys the agent's unit trusted, and the owner removes from that unit, before generating, any key the box should no longer trust.
4. `sudo -H -u _kiln-<box> kiln doctor --dir <checkout>`:
   - the boundary holds;
   - the engine is the box's own and pinned;
   - the push probe passes (#204);
   - no `uid ≥ 500` warning.
5. Watch one trusted run and one untrusted run through the box's log.

Rollback per box is the script's own: the agent plist moves back, the daemon is booted out, and the home's mode is restored (ADR 0015).

### Waves
1. **The boxes that publish nothing and hold no key:** devatlas, episteme-api, lexora, netrun, nexa and rollops-studio. Start with one, measure, then the rest.
2. **The boxes that hold the cluster key but publish nothing:** armada, dispatch, skene and tokenops-team. They move *without* their key: drop `KILN_COSIGN_KEY` and `KUBECONFIG` (signing-migration action **A**), which removes the production credential at the same time.
3. **The boxes with no key yet:** commerce-service and senat-os (action **C**, a repository key before their first tag).
4. **The signing boxes, last:** nox-intelligence, vorhut, kraftsport-coach and pet-medical (action **B**). They move together with their repository key (ADR 0012), whose post-quantum identity is made for `_kiln-<box>` (`kiln signing identity`) rather than the operator, so it is never held by a shared uid. pet-medical's wrapper needs its secrets moved into the box user's keychain or files first (signing-migration *pet-medical*).

#237 closes for each box as it moves, and fully when the last one has. #262 part 2 closes once no two boxes share a user. #279's shared-uid part closes once each box's ledger is its own user's.

## What it does not close

- **Within one box**, its untrusted and trusted runs still share a uid. A fork's run can rewrite that box's own clone, ledger and baselines together, read its own signing identity (S3), and start containers on its own engine. The sweep and the kept hashes cover what they cover. The structural fixes are:
  - S3's signer under a uid no build step runs as;
  - #279's state directory owned by a uid no run has;
  - untrusted runs in a VM.
- **Shared tools:** `/opt/homebrew/bin` and kiln itself are the operator's, and every box runs them (ADR 0015 *Shared tool paths*). Once every box has moved, no box runs as the operator, so a box's run can't write them. Root-owned tool directories close it entirely.
- **A box left on the operator's account** keeps all of rows 1–6 until it moves.

## Open

- **The seventeenth box:** the owner counts 17, and 16 kiln LaunchAgents are loaded. Name and check it before any box migrates.
- **E:** decided after C is measured.

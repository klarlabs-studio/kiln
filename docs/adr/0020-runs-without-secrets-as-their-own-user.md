# ADR 0020: Runs without secrets as their own user

- Status: **Accepted** (owner, 2026-12-22): option A, as written. Nothing is applied to any box yet: kiln's code lands off by default, and each box turns it on when it migrates (#295).
- Deciders: owner
- Amends: [ADR 0015](0015-boxes-run-as-their-own-user.md) and [ADR 0017](0017-a-user-per-box.md) (a user per box). Related: #295 (release readiness), ADR 0019 (trust-scoped caches, proposed in #338), #340 (fresh caches for publishing runs), #339.

## Decision, in plain words

**Every box gets a second user, `_kiln-<box>-pr`, and everything without secrets runs as that user. It is created in the same root script that creates the box user (#295), so the owner migrates each box once, not twice.**
- **Who that covers:** fork pull requests, same-repo pull requests and scrubbed tasks. Their gate, setup and scanner run as `_kiln-<box>-pr`.
- **What ADR 0017 left open:** a user per box separates boxes from each other, but a box's trusted runs and its untrusted runs still share one uid. On macOS, where runs without secrets have no confinement, what that uid can write a pull request's gate can change for the box's next release. By kind:
  - caches;
  - tool configuration;
  - toolchains;
  - processes left running.

  Fresh caches for publishing runs (#340) close the cache part only.
- **What a second uid gives:** the boundary the kernel already enforces between users. Untrusted runs then can't write anything the box's trusted runs read.
- **The mechanism: a root-owned helper, started through one narrow `sudo` rule.** The box user may run exactly one root-owned program, as exactly one other user (`_kiln-<box>-pr`), never as root. See option A.
- **Not chosen: a launchd job per run** (option B).
  - Starting a job as another user needs root each time.
  - A long-lived runner daemon as the untrusted user avoids that, but it can't be told apart from what a gate leaves running, which breaks the sweep.
- **kiln never runs as root.**
  - The owner runs the reviewed root script once per box, as today (ADR 0015, ADR 0017).
  - After that, the only privileged program involved is the system's own `sudo`. It runs the helper as the *untrusted* user, under a rule that names that one helper and that one user.
  - No kiln process, and no helper process, ever has uid 0.
- **Linux stays Landlock only.** Landlock already gives runs without secrets this boundary (worktree, untrusted Go cache, scratch). A second uid on Linux is not part of this decision.
- **Docker for runs without secrets is not decided.** It stays an open question (see *What it doesn't close*).

## Context

**After ADR 0017, on macOS, a box's runs without secrets have the box user's uid and no confinement.** What they can write, and the next trusted run of that box reads, falls into four kinds: caches, tool configuration, toolchains, and processes left behind. Fresh caches for publishing runs (#340) and the environment settings that come with them close the caches and part of the tool configuration, not the rest.

**What a box user already closes:**
- The sweep turns on (uid below 500) and kills leftovers after each run.
- The operator's `/opt/homebrew` and kiln binary become unwritable to boxes.

**What it doesn't close:** anything inside the box's own home or `TMPDIR`.

**ADR 0017's "What it does not close"** lists the structural fixes: the signer under a uid no build step runs as, #279's state directory under a uid no run has, and untrusted runs in a VM. This ADR is the uid half of that list, for runs without secrets.

## Options

### A. A root-owned helper, started with one `sudo` rule per box (chosen)

**Installed by the root script, once per machine and once per box:**
- **Per machine:** `/Library/Kiln/libexec/kiln-untrusted`, a small, separate helper binary.
  - Owned by root, mode 0755, in root-owned directories.
  - It does three things only, each running as the user `sudo` switched to:
    - `exec`: start a command in a given directory with a given environment, read from the helper's standard input (see *The environment*);
    - `sweep`: kill every process of its own uid;
    - `remove`: delete a worktree or scratch it created.
  - It changes rarely, so a kiln release seldom needs a new root step.
- **Per box:**
  - **The user:** `_kiln-<box>-pr`, a hidden uid from 400–499, shell `/usr/bin/false`. Its home is `/Library/Kiln/untrusted/<box>`: root-owned parent, the user's own 0700 home.
  - **The sudo rule:** `/etc/sudoers.d/kiln-<box>`, checked with `visudo -c`:
    ```
    _kiln-<box> ALL=(_kiln-<box>-pr) NOPASSWD: /Library/Kiln/libexec/kiln-untrusted
    ```
    The rule can't name root as the target. sudo's `env_reset` stays on; the environment travels over the helper's standard input.
  - **A shared group:** `_kiln-<box>-run` (box user and untrusted user), for the hand-over directories below.
  - **A parent for the hand-over directories:** `<box home>/handover`, owned by the box user, mode 0750, group `_kiln-<box>-run`. The untrusted user can enter it but not create anything in it.

**How a run without secrets goes:**
1. **kiln, as the box user, makes a new hand-over directory for this run only:** `<box home>/handover/<random>`, created with `MkdirTemp`, group-writable and setgid. kiln makes the worktree inside it.
   - **The hand-over directory is per run, not per box.** A per-box one would let one untrusted run leave tool configuration in a parent of the next run's worktree, where tools that search upward would find it.
   - Each run's directory is new and empty when it starts, and removed when it ends. Its parents (`handover`, the box home and up) are the box user's or root's, and the untrusted user can't create anything in them. So a tool's search of parent directories finds nothing the untrusted user left, in this run or an earlier one.
   - Configuration inside the worktree is the commit's own.
2. **kiln calls `sudo -n -u _kiln-<box>-pr /Library/Kiln/libexec/kiln-untrusted exec …`**, passing the environment on the helper's standard input. What the run may write is what Landlock grants on Linux today:
   - the worktree;
   - the untrusted Go cache, now owned by `_kiln-<box>-pr`;
   - the timings and throwaway warden-key directories;
   - a scratch `HOME`/`TMPDIR` under its home.
3. **Cancellation:** kiln can't signal another uid's processes. sudo relays SIGTERM and SIGINT to the helper, and the helper to its process group. After the run kiln calls `kiln-untrusted sweep`, which kills every remaining process of the untrusted uid. That's the sweep, and exact: no process of that uid is meant to outlive a run.
   - **The sweep runs before kiln reads anything the run wrote,** so no process of the untrusted user is alive while kiln reads its files. That narrows the check-then-use windows in the table below to what the run left on disk, not what is still changing.
4. **Clean-up:** kiln calls `kiln-untrusted remove` for what the untrusted user created, then removes the run's hand-over directory itself.

**Two untrusted runs at once.** The sweep kills every process of the untrusted user, so two runs of one box at once would kill each other's processes.
- **Today kiln never runs two of a box's runs at once.** Every path that runs a box's work takes the repository's lock first (`withRepoLock`: `kiln watch`'s tick, `kiln run`, the MCP `kiln_run`, `kiln prune`), and a second one waits or is refused. The machine's build slots allow several *boxes* at once, each with its own untrusted user, so the sweeps never meet.
- **#190's parallel workers would change that.** If one box ran several jobs at once, one untrusted user per box would no longer do. Each concurrent worker slot would need its own untrusted user (`_kiln-<box>-pr1` … `-prN`), each with its own sudo rule, sweep and caches. The sweep can't be narrowed to one run's processes on macOS: nothing a process can't shed marks it as the run's (see `procsweep`). **So this ADR fixes N at 1 per box. Raising it is part of #190's design, and costs one more user per worker slot, created by root.**

**What the box user reads that the untrusted user wrote.** After a run, kiln (as the box user) reads files the untrusted user could have made into links, FIFOs, devices or hard links. A hard link keeps its target's owner, so the rule for every such read is an owner check on the open descriptor, not anything about which links the system allows. What covers each, and what A needs:

| What kiln reads | What covers it | What A needs |
|---|---|---|
| **The step timings file** (#192) | `prove/timings_unix.go`: opened `O_NOFOLLOW` and `O_NONBLOCK`, then `fstat`: a regular file, one link, **owned by kiln's own uid**, read through a size limit | **The owner check must accept the untrusted uid** for these runs (the file is now the untrusted user's). Otherwise unchanged. |
| **The worktree's git state** (its index, its `.git` file) | git itself, run by kiln with hooks, `fsmonitor` and protected config off (`execx.HardenGit`, B2-E1). The gitguard records the clone's config and hooks, which the untrusted user can't write under A (the clone is the box user's). The worktree's `.git` file could point git elsewhere (B2-T4). | Under A the untrusted user can rewrite only its worktree's own index and `.git` file. **kiln runs no git that reads the worktree after the run:** the worktree is removed through the helper (row below), and only then does kiln run `git worktree prune`, which reads the clone's own administrative entries (the box user's), not the worktree. The run-path change checks this in the code. |
| **Task outputs kept with `keep:`** (`task/keep.go`) | Each match is resolved and must stay inside the worktree; directories are skipped. Since #341 a match is opened `O_NOFOLLOW` and `O_NONBLOCK`, and only a regular file is copied, checked on the descriptor. A file with several hard links is copied: builds make them on purpose. | **For a run as the untrusted user, also check the owner on the open descriptor:** the file must be owned by the untrusted uid, as the timings file is owned by kiln's. A hard link the untrusted user made to another user's file keeps that file's owner, so it is refused whether or not the system let the link be made. Hard links to the build's own files stay allowed: they are the untrusted user's. |
| **The worktree, for removal** | `os.RemoveAll` doesn't follow links. The box user can't change the untrusted user's read-only directories. | Removal goes through `kiln-untrusted remove` as the untrusted user, then the box user removes the empty per-run directory. |
| **The untrusted Go cache** | Read only by runs without secrets, never by trusted ones (B2-T1) | Owned by the untrusted user. Trimmed through the helper. The box user never reads it. |
| **Anything else kiln reads from the run's hand-over directory** | Nothing general today: each read has its own checks | **The same rule for every read:** opened `O_NOFOLLOW` and `O_NONBLOCK`; on the descriptor, a regular file owned by the untrusted uid; read through a size limit. The run-path change lists each such read, and a test fails one that lacks the rule. |

**The environment.** There is no environment file.
- **How it travels:** kiln passes the run's environment to the helper over its standard input (a pipe), and the helper reads it before it starts the command. The command's own standard input is then `/dev/null`, as for a gate today.
- **Who can read it:** only the helper process, which runs as the untrusted user, and the run it starts gets it anyway. Nothing is written to disk, so there's nothing to delete and nothing another process can read later.
- **What it holds:** the environment a run without secrets gets today. It's scrubbed by `execx.Scrub`, so it never carries the box's secrets (tokens, keys, `KILN_*` secrets), plus the run's own paths: worktree, untrusted Go cache, scratch `HOME`/`TMPDIR`.
- **Bounded:** the helper reads at most a fixed size and refuses anything that isn't `NAME=value` lines.

**Costs:**
- **Per box:** one more user, group and sudoers file, all in the root script that already runs.
- **Per machine:** one root-owned helper. Updating it is a root step, rare by design.
- **In kiln:** the hand-over directory and its permissions; git access to the clone's objects (the group reads them; the untrusted user writes only its worktree's index, as under Landlock); and making the untrusted Go cache the untrusted user's.
- **Tests:** real-uid tests need root to set up. Linux CI can create users in a container; macOS can't in CI. So the macOS path is checked on a scratch box by the owner, with a doctor check that runs as both users.

**Risks:**
- **A sudoers mistake.** Mitigated: the rule is generated, checked with `visudo -c`, names one binary, one target user and never root, and doctor checks it.
- **A bug in the helper,** which runs as the untrusted user and can therefore only ever do what that user can.

### B. A launchd job per run (not chosen)

**B1, a LaunchDaemon submitted per run with `UserName = _kiln-<box>-pr`:** submitting a job in the system domain, or as another user, needs root every time. Rejected: there would be a root step per run, which "kiln never runs as root" rules out.

**B2, one long-lived runner as the untrusted user**, installed once by root (`KeepAlive`). The box's kiln hands it runs over a Unix socket, checking the peer's uid.
- **Good:** no sudo.
- **Bad:**
  - The runner is a process of the untrusted uid that must outlive runs. A gate can kill it, or replace anything it reads from the untrusted user's files, which taints the next untrusted run (not a trusted one).
  - The sweep can no longer be "every process of that uid", because it has to spare the runner. A leftover can then hide by imitating it.
  - It's a second daemon per box to install, watch and upgrade.

### C. Do nothing beyond ADR 0017 and fresh caches (not chosen)

Runs without secrets keep the box user's uid. Tool configuration, toolchains and anything else of that kind in the box's home stay writable by them. The sweep still kills leftovers after a run. This would be honest only if the threat model said so per box.

### D. `sandbox-exec` with a write profile (not chosen)

- **Pros:** no new users, no root step.
- **Cons:** deprecated by Apple, with undocumented profile semantics, and behaviour can change with any macOS update. It needs real-kernel tests to be trusted.
- **At most an interim bound for a box that can't migrate yet, not the plan of record.**

## Decision

The owner chose **A**, as written above:
- **The untrusted user is created in the #295 migration's root script,** beside the box user, for every box, even before `KILN_UNTRUSTED_USER` is turned on: one root pass per box.
- **kiln's code for A lands first, off by default,** behind a unit setting `KILN_UNTRUSTED_USER=_kiln-<box>-pr`, and **fails closed** (see *Rollback*). Doctor checks the setting, the sudo rule and the helper.
- **The owner turns it on per box** when that box migrates.
- **Linux stays Landlock only.**
- **Docker for runs without secrets is not decided** and stays an open question.

## What the owner does per box

Added to ADR 0017's per-box steps. These sit in the same root script; nothing extra outside it:
1. **Review the root script.** It now also creates `_kiln-<box>-pr`, its group and home, the hand-over parent and `/etc/sudoers.d/kiln-<box>`, and runs `visudo -c` on it.
2. **The first time on a machine,** it installs `/Library/Kiln/libexec/kiln-untrusted` too.
3. **Run it with `sudo`,** as for ADR 0017.
4. **Check as the box user:** `sudo -H -u _kiln-<box> kiln doctor --dir <checkout>`. It runs `true` through the helper as the untrusted user, makes and removes a per-run hand-over directory, and checks that the untrusted user can't write the box's home, `TMPDIR`, caches, toolchains or clone.
5. **Watch one untrusted run** in the box log. Its processes run as `_kiln-<box>-pr`, and none survive it.

**The owner's hands-on work per box, counted rather than timed.** No duration is given: nothing here has been run on a box, and the script's length isn't known until it's written. For one box, with ADR 0017's steps and this ADR's together:

| # | Step | Owner's action |
|---|---|---|
| 1 | Generate the root script | one command: `kiln box install --user …` |
| 2 | Copy it to a root-only place and **read it** | one copy, plus reviewing the script. The only step whose effort depends on something not yet known: the script's length. |
| 3 | Run it | one `sudo` command |
| 4 | Boxes using Docker only: start the box's engine and reinstall to pin it | two commands |
| 5 | Pin the box's warden key in its unit | one reinstall, or editing one setting |
| 6 | Run doctor as the box user and read its result | one command |
| 7 | Watch one trusted and one untrusted run in the box log | waiting for two runs, then reading the log |

- **Commands typed:** five to seven per box (seven with Docker).
- **Reads:** one script and one doctor report.
- **Waits:** two runs.
- **This ADR adds no step of its own:** its parts are in the same script (step 2's review gets longer) and the same doctor check (step 6).
- **Once per machine:** installing the helper (in the first box's script) and the GitHub App (ADR 0017).

## Rollback

**Per box**, without touching the others, and without a root step for the first part:
1. **Reinstall the box's unit without `KILN_UNTRUSTED_USER`** (no root step). Runs without secrets go back to the box user, as under ADR 0017. kiln refuses no runs because of the rollback.
2. **Optionally, as root:**
   - remove `/etc/sudoers.d/kiln-<box>`;
   - delete `_kiln-<box>-pr`, its group and its home;
   - empty the untrusted Go cache it owned.
3. **When no box uses it any more,** remove the helper.

**Fail closed:** while `KILN_UNTRUSTED_USER` is set but the helper, the sudo rule or the user is missing or wrong, kiln **refuses** runs without secrets, with doctor's reason. It never falls back to running them as the box user, which would quietly lose the boundary.

## What happens to a box that isn't migrated

- **Still on the operator's account** (no box user): unchanged. Runs without secrets run as the operator, as today, with every gap ADR 0017 lists; doctor's `uid ≥ 500` warning stays. `KILN_UNTRUSTED_USER` needs a box user (the sudo rule names it), so doctor refuses the setting on such a box.
- **Migrated to a box user, without the untrusted user turned on:** as ADR 0017. Doctor adds a warning that runs without secrets share the box's uid, so they can write what its releases read.
- **Linux boxes:** unchanged. Landlock confines runs without secrets; the setting is accepted there too, but not needed.

## What it doesn't close

- **The Docker engine (open question).** If untrusted runs keep access to the box's engine (service containers), a gate can still affect the images and build cache on the engine the box's image releases use (B2-E2). The candidates, none decided:
  - no Docker for runs without secrets;
  - a second engine per box owned by the untrusted user (one more VM);
  - image releases with `--no-cache --pull` on the box's engine.
- **The shared tools** in `/opt/homebrew` stay the operator's: unwritable to both box users, as ADR 0017 says.
- **The box's own trusted runs** still share the box user's uid with each other, as intended: they are the box.

## Questions settled by this decision

1. **A, B, C or D:** A.
2. **Create the untrusted user in the #295 root script now,** even if `KILN_UNTRUSTED_USER` comes later: yes.
3. **Linux:** Landlock only.

**Still open:** Docker for runs without secrets (above).

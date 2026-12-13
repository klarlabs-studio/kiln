# ADR 0007: A relinked tool is not a planted one

- Status: proposed (2026-12-13)
- Deciders: owner
- Issue: #173 (relaxes part of #167, threat model B2-E6)

## Context

The tool guard (#167, [B2-E6](../threat-model.md)) records every entry of
every `PATH` directory the box user can write when a run without secrets
starts. A trusted run refuses while any entry is new or different. For a
symlink, "different" meant the link's own inode, size, mtime or ctime, or
those of the file it resolves to.

Codex's long-running `app-server` daemon re-creates `~/.local/bin/codex` and
`codex-code-mode-host` from time to time. Each time the link is a new inode
pointing at the same release, whose file nobody touched (on the operator's
machine on 2026-12-13: link ctime 07:59:59, target inode 1799692334, ctime
23:54:48 the night before). Every such relink during or after an untrusted
run stopped trusted runs on every box: 73 failed jobs on one box alone.

Taking `~/.local/bin` off the box `PATH` is not an option: pet-medical runs
`~/.local/bin/kiln-box`, and devatlas and skene use warden `agent: auto`.

## Decision

### 1. A relink passes

A recorded symlink whose own entry changed passes as a **relink** when all
of these hold. Otherwise it is a change, as before:

- the record has the path it resolved to (`Resolved`, all links followed;
  records from before this change have none, so they refuse as they did),
- it resolves to the same path now,
- the file there has the same device, inode, size, mtime and **ctime** as
  recorded, and both the recorded and the current stat carry a non-zero
  inode and ctime (the portable `stat_other` fallback has neither, so there
  a relink always refuses),
- the link did not change while it was read: its own entry is read before
  and after following it, and both reads must agree.

A relink is logged with the link and the record. The record is not
re-taken, so every later check compares against the original again.

**Why file identity and not a content hash or a code signature.** The box
user cannot set ctime. Every write, chmod, rename or new hard link moves it,
and the inode pins the file. So the same inode with the same ctime is the
same bytes, without reading 290 MB of codex on every check. A code-signature
check is weaker. It accepts any validly signed binary, such as an older,
vulnerable codex from the same vendor or another signed tool swapped in at
that path. It is also macOS-only and means shelling out to `codesign`
before the guard has finished checking. One consequence: if an updater
re-extracts identical bytes into a new file, that is still a change, and
the guard stays fail-closed.

### 2. Runs outside a box are unchanged

A `kiln run` outside every installed box (a developer's or an agent's
scratch clone, usually token-less and so treated as a fork) records
host-wide from `Watch`, as on `main`. An earlier draft of this change kept
such a record to the run's own directory and moved it host-wide only if
`Finish` saw a change. Review showed that fails open:

- a box's trusted run that starts while the local run is still going does
  not see its plant;
- a `kill -9` or a crash before `Finish` leaves the record invisible for
  good;
- a plant removed before `Finish` and put back afterwards evades the
  promotion.

What #173 needs is the relink rule, and that rule covers these runs too.
Tests pin it: `TestABoxCheckDuringARunOutsideABoxRefusesItsPlant`,
`TestARunThatNeverFinishesStillBlocks`,
`TestAPlantRemovedBeforeFinishAndReplantedStillBlocks`, and the CLI test
`TestAForkRunOutsideABoxRecordsHostWide`.

### 3. The refusal names every record behind it

The refusal names each record file, the run's directory, and the run's
start and finish times. For each changed path it says whether the change came
**during that run** or **after it finished**, judged by the path's ctime
against the recorded finish. It also gives the `ack-tools` command for each
record.

## Threat model

The attacker is a fork's gate, running as the box user, possibly leaving a
process behind (B2-E6). It wants a trusted run to execute its bytes.

| Attempt | Outcome | Test |
|---|---|---|
| Re-point the link at another file | resolved path differs: refused | `TestARelinkThatChangesWhatRunsStillRefuses/pointed_at_another_file` |
| Re-point a link further down the chain (`current → releases/2`) | resolved path differs: refused | `…/via_the_chain` |
| Rewrite the target in place, even restoring size and mtime | ctime moves: refused | `…/the_target_rewritten_in_place*` |
| Write through a hard link made before the record | same inode, ctime moves: refused | `TestATargetRewrittenThroughAHardLinkRefuses` |
| Replace the target with another file of the same name (same bytes even) | inode differs: refused | `…/the_target_replaced_by_another_file_of_the_same_name` |
| Replace the link with a hard link or a copy of the target | no longer a link: refused | `…/the_link_replaced_by_*` |
| A new link name to the same file | new entry: refused | `…/a_new_name_linked_to_the_same_file` |
| Relative link made absolute, or the reverse, same file | same resolved file: relink | `TestARelinkToTheSameUntouchedFileIsNotAPlant` |
| Dangling link re-created, its target then created | nothing to compare: refused | `TestARelinkedDanglingLinkRefuses` |
| Old record (no resolved path) plus a relink | cannot be shown a relink: refused | `TestARecordWithoutResolvedPathsRefusesARelink` |
| Swap the link while the check reads it | the two reads of the entry differ: refused | `TestALinkSwappedDuringTheCheckIsNotARelink` |
| Swap the link away, then back before the next check | refused while swapped; a relink once back | `TestALinkSwappedAwayIsCaughtWhileItIsSwapped` |
| A platform whose stat has no inode or ctime | identity unprovable: refused | `TestARelinkWithoutInodeOrChangeTimeIsAChange` |
| Plant during a run outside a box, checked mid-run or after a kill | record is host-wide from `Watch`: refused | `TestABoxCheckDuringARunOutsideABoxRefusesItsPlant`, `TestARunThatNeverFinishesStillBlocks` |

**Residual, check versus exec.** A process a fork left behind can swap a
link after a trusted run's check, let that run execute the swapped-in file,
and swap the link back before the next check. #167 caught that afterwards,
because the link was then a new inode. This change does not. It opens no
new capability, though. The same process could already plant `git` under
a new name ahead of `/usr/bin` and delete it again before the next check;
a removed entry is not a change, by design (#167). Both are the window
between check and exec that a check cannot close, and the threat model
already lists it for a trusted run in flight. The structural fix is still
the Lima VM, which removes the shared uid. A test pins this residual so
that changing it is a deliberate decision.

**Limit: only the file a link resolves to is fingerprinted.** The rule
proves that the entry file is the same, nothing more. It does not cover
sibling executables the tool starts from its own directory (codex's
`codex-exec-server` next to `codex`), nor the dylibs or shared objects it
loads from a path the box user can write. If such a file lies outside
every watched `PATH` directory, the tool guard never recorded it, under
#167 or here. A fork's gate that rewrites `releases/<v>/bin/codex-exec-server`
is not seen. The relink rule does not widen this gap, since a relink of
the entry never vouched for the siblings, but it does not close it either.
Closing it would mean recording every file under each resolved target's
directory tree. That is a different and much larger guard. It belongs
with the confinement fix, not here.

**Limit: the records live where the attacker can write.**
`~/Library/Caches/kiln/toolguard` (or `KILN_TOOLGUARD_DIR`) belongs to the
box user, and so does a fork's gate. The gate can rewrite a record so that
it matches its plant, add a resolved path that turns its swap into a
"relink", or delete the record outright. That residual sits under B2-E6
from #167 on; the relink rule does not create it. Signing or MACing the
records would not help, because the key would be just as readable by the
same uid. The only mitigations are confinement that keeps the gate off the
store: Landlock on Linux, which already confines the gate to its worktree,
and the Lima VM on macOS.

## Consequences

- A Codex (or Homebrew, or rustup) relink to an untouched file no longer
  stops boxes. An upgrade that installs new bytes still does, until
  `kiln box ack-tools`, as before.
- Records taken by kiln before this change refuse a relink until they are
  re-taken: by the next untrusted run, or by `ack-tools`.
- Token-less runs in scratch clones still hold every box to their record,
  from the moment they start. Only the relinks they happen to see no longer
  block.
- The refusal is longer: one sentence per record.

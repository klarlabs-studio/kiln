# ADR 0003: A gate that fails on an oversubscribed machine is inconclusive

- Status: proposed (2026-12-10)
- Deciders: owner

## Context

On 2026-12-10 the armada box failed PR #251's gate. A vitest worker timed out
starting while the machine's one-minute load was 69.8 on 10 cores. The same
commit passed at load 3. warden saw it ("roughly 7.0x oversubscribed... warden
cannot tell which, so the verdict above stands"), but kiln recorded the failure
as `CauseCommit`. That holds a commit for 24 hours unless the inputs change, and
posts "gate failed" on the pull request.

Kiln already bounds its own work. `KILN_MAX_PARALLEL` (default 1) is a
machine-wide slot shared by every box agent of the user, and the boxes logged
slot waits that morning. The load came from outside kiln: agent sessions and
builds on the same Mac.

## Options

1. **A host-wide cap on box runs.** It already exists (build slots). It cannot
   see work kiln does not run, which is where the load came from. Lowering it
   further changes nothing at one slot.
2. **Staggered schedules.** These spread kiln's own start times, which the slot
   already serialises. They do nothing about other work on the machine and add
   per-box launchd configuration to keep in step.
3. **Report oversubscription as an infrastructure failure.** Kiln reads the load
   itself while the gate runs. A gate *rejection* at or above a threshold per
   core is attributed to the environment and retried on the 15-minute backoff,
   and the check says the result is inconclusive. It covers load from any
   source. It needs no parsing of warden's text, because kiln samples the load
   itself.

## Decision

Option 3.

- `ports.MachineLoad` reads the load per core: `vm.loadavg` on darwin,
  `/proc/loadavg` on Linux. Other systems give no reading, which claims nothing.
- The engine samples it when the gate starts, every 10 seconds while it runs,
  and when it ends, and keeps the peak.
- A gate failure (`ErrGateFailed`) whose peak reached `KILN_OVERSUBSCRIBED_LOAD`
  (default 3, `0` disables) becomes `ErrOversubscribed`, which `causeOf` maps to
  `CauseEnvironment`.
- The prove check stays red ("gate inconclusive: the machine was
  oversubscribed"). A neutral conclusion would post a success commit status for
  an ungated commit.
- Unchanged: a pass under load (load makes a sound change miss a deadline, not
  an unsound one pass); a gate that could not run; a phase timeout; tasks.

The default of 3 per core: one build slot keeps kiln's own gate near one
runnable process per core, so 3 means two cores' worth of other work per core.
#251 failed at 7.

## Consequences

- A sound change no longer waits a day, or a person, after a load spike. It is
  retried in 15 minutes.
- A commit whose *own* gate drives the load past the threshold and fails is
  retried each hour instead of settling. It stays red throughout, so nothing
  merges on it. The box log shows the peak each time.
- Load from elsewhere still slows gates and can still time out a phase. This
  decides attribution; it does not make room. Admission control (deferring a
  build until the load drops, like a full slot) is the complementary step, and
  is left for when attribution alone proves insufficient.
- Tasks (`Kiln / <task>`) are not covered. Their failures stay the commit's,
  as before.

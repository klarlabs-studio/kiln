# ADR 0003: A gate that fails on an oversubscribed machine is inconclusive

- Status: accepted (2026-12-10, #115); amended the same day to add admission;
  amended 2026-12-16 to bound a gate's own load (#211)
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

Option 3, in two parts: attribute a failure under load to the machine (#115),
and do not start a gate under load in the first place (admission). The second
part is the "admission control" this ADR first left as a follow-up.

### Attribution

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

### Admission

- Same port. Once `kiln watch` / `poll` holds a build slot, it reads
  `ports.MachineLoad` before the run starts. At or above `KILN_ADMIT_LOAD` (default 2,
  `0` disables) it waits, re-reading every 15 seconds, for at most
  `KILN_ADMIT_WAIT` (default 10 minutes, `0` defers at once). It logs before
  the wait (load, threshold, bound) and when it ends (load, time waited).
- Still loaded at the end of the wait, the build is deferred to the next tick,
  the way a full machine (`ErrNoBuildSlot`) defers it. The error is
  `ports.ErrMachineLoaded`, the slot is released, nothing is written to the
  ledger, and the rest of the tick is deferred without waiting again. A
  deferral is not a failure, so the commit is neither blamed nor backed off.
- The wait happens while the slot is held. If the box gave the slot back, every
  box on the machine would queue for the same dip and start together.
- A load kiln cannot read admits the build. `kiln run`, kilnd, MCP and
  scheduled tasks are not held.
- 2 is below the inconclusive threshold of 3, so a gate that starts has a
  core's worth of headroom before its result stops counting. With the
  15-minute slot wait, 10 minutes keeps a tick inside the half-hour box
  interval.

Admission without attribution would still blame the commit for load that
arrives after the gate starts. Attribution without admission would keep
starting gates that are likely to come back inconclusive. Each covers the
other's gap.

## Consequences

- A sound change no longer waits a day, or a person, after a load spike. It is
  retried in 15 minutes.
- A commit whose *own* gate drives the load past the threshold and fails is
  retried until the bound below stops it. It stays red throughout, so nothing
  merges on it. The box log shows the peak each time.
- Load from elsewhere no longer starts a gate. Load that arrives once a gate
  has started still slows it and can time out a phase; attribution covers the
  rejection, not the timeout.
- On a persistently loaded machine, boxes defer tick after tick. Nothing is
  recorded, so the PR check stays pending (or keeps its last result), and the
  box log shows the deferral each tick. That is the honest state: the commit
  has not been gated. The fix is on the machine (see docs/operating.md), or
  `KILN_ADMIT_LOAD=0`.
- `kiln run` is not held. An operator who asks for a run by name gets it, and
  attribution still covers its result.
- Tasks (`Kiln / <task>`) are not covered. Their failures stay the commit's,
  as before.

## Amendment: a gate's own load (#211, 2026-12-16)

### Context

The consequence above, "retried each hour instead of settling", turned out to
mean forever. On 2026-12-15 lexora's gate (`parallel: true`, an uncapped
`go test -race ./...`, golangci-lint, nox, `npm run check`, govulncheck) took
a 10-core Mac to 3.1–8.7 per core by itself. Admission let each run start,
because the machine was quiet, and attribution called each failure
inconclusive. 20 of 22 runs in 7 hours ended that way, each holding the
machine's only build slot. A retry recreated the load every time.

### Options

1. **Compare the load at the start with the peak.** Below the threshold at
   the start and at or above it later looks like the gate. But admission only
   starts a gate below `KILN_ADMIT_LOAD` (2 per core), so nearly every watch
   run starts quiet by construction. Other work arriving mid-gate (agent test
   runs at 3.3–3.7 per core, #190's 2026-12-15 measurement) would read as the
   gate's. Not enough on its own.
2. **Measure the gate's own CPU.** `getrusage(RUSAGE_CHILDREN)` before and
   after the gate gives the CPU time of the gate's process tree once it has
   exited, since each process folds in the children it reaped. Divided by
   the gate's wall time and the machine's cores, that is the gate's share of
   the machine. It cannot be subtracted from the load average, which counts
   runnable processes rather than CPU time. It does separate the two cases:
   a gate that saturates the machine by itself has a share near 1, and a
   modest gate beside heavy other work gets a small slice. The figure covers
   the whole kiln process, so work kiln runs beside the gate counts with it.
   One build slot per machine keeps that to the gate.
3. **Bound the inconclusives per commit.** Stop after N in a row, whatever the
   load's source. Simple, but it would also stop a sound commit on a machine
   that is busy with other work for an afternoon, which is exactly the case
   the original decision retries.

### Decision

All three, each covering another's gap. Each inconclusive run records
`load.start`, `load.peak`, `load.gate_share` and `load.gate_driven`. A run is
gate-driven when the machine was below the threshold at the start (option 1
rules runs out but decides nothing) **and** the gate's own processes used at
least `SelfLoadShare` (half) of the machine's CPU over the gate (option 2
decides). A share that cannot be read is not gate-driven. Only an unbroken
run of `SelfOversubscribedLimit` (3) gate-driven inconclusives of one commit
on one ref, under the same inputs fingerprint, pauses the retries (option 3):

- The run that reaches the bound fails with `ErrSelfOversubscribed`, which
  wraps `ErrOversubscribed`: still `CauseEnvironment`, still red. The check
  reads "gate inconclusive: the gate oversubscribes the machine by itself" and
  names the fix (cap the gate's parallelism) and the hand retry. It never
  turns into a pass.
- `Decide` returns `Stopped` and the watch loop holds the commit for
  `SettledRetry` (24 hours), as for a commit the gate rejected. A misread is
  never sticky: the daily recheck runs the gate again.
- A new commit, a changed inputs fingerprint (kiln, tool versions, pipeline),
  an inconclusive that was not gate-driven, or any other result in between,
  starts the count again.
- `kiln run` does not consult `Decide`, so the owner can always retry.
- `kiln status` shows the readings. `kiln doctor` lists, per ref, the latest
  run's head when it is held back under the current fingerprint and finished
  less than a day ago. An older head drops out once the newer head has a run
  of its own, and a closed pull request once its last run is a day old; until
  then both are still listed. Doctor computes the fingerprint from its own
  environment, tool versions from its PATH included, so a `kiln doctor` run
  from an interactive shell can differ from the box's and list too much or
  too little.

Half the machine: lexora's gate kept a 10-core Mac at 3.1–8.7 runnable
processes per core by itself, so it held every core. A gate running four
processes beside 35 of others gets about a tenth. Three runs because the
backoff spaces them 15 and 30 minutes apart, which costs about an hour of
slots, not a day of them.

The start reading is the one-minute average taken just before the gate, after
the checkout and setup, so it lags. That is acceptable because it only rules
runs out; the gate's CPU decides.

### Consequences

- A gate like lexora's costs three runs and then one a day, not one an hour,
  and its check says what to change. Its parallelism cap is a repository
  change (lexora#62).
- A sound commit on a machine busy with other work is retried as before when
  its gate used less than half the machine, even if that work arrives after
  the gate started.
- A heavy gate is counted even when other work caused the overload. The share
  is an average over the whole gate, so an uncapped `go test` holding about
  one runnable process per core for 20 minutes, followed by a late burst of
  other work, reads as gate-driven. Its own load is then a real part of the
  problem, and the daily recheck and `kiln run` still apply.
- On a system without `getrusage`, no run is gate-driven, and the behaviour
  is the original decision's.
- A cap that lives in the repository, not in the pipeline, needs a new
  commit to take effect, which resets the count anyway.

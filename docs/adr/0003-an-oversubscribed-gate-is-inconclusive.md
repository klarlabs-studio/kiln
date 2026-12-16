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

1. **Subtract the gate's own load.** Read the CPU time of the gate's process
   tree and judge only the rest. The load average counts runnable processes,
   not CPU time, so the two do not subtract cleanly, and warden's tree spans
   compilers, test binaries and npm. Precise in theory, fragile in practice.
2. **Compare the load at the start with the peak.** The engine already reads
   the load when the gate starts. Below the threshold then and at or above it
   later means the load most likely came with the gate. Other work that
   starts alongside it looks the same, so one such run proves nothing.
3. **Bound the inconclusives per commit.** Stop after N in a row, whatever the
   load's source. Simple, but it would also stop a sound commit on a machine
   that is busy with other work for an afternoon, which is exactly the case
   the original decision retries.

### Decision

Options 2 and 3 together. Each run records `load.start`, `load.peak` and
`load.gate_driven` (start below the threshold, peak at or above it). Only an
unbroken run of `SelfOversubscribedLimit` (3) gate-driven inconclusives of one
commit on one ref, under the same inputs fingerprint, stops the retries:

- The run that reaches the bound fails with `ErrSelfOversubscribed`, which
  wraps `ErrOversubscribed`: still `CauseEnvironment`, still red. The check
  reads "gate inconclusive: the gate oversubscribes the machine by itself" and
  names the fix (cap the gate's parallelism) and the hand retry. It never
  turns into a pass.
- `Decide` returns `Stopped`. The watch loop reports the commit as stopped
  each tick and does not run it, with no daily recheck: the evidence is the
  same until something changes.
- A new commit, a changed inputs fingerprint (kiln, tool versions, pipeline),
  an inconclusive whose load was already high at the start, or any other
  result in between, starts the count again.
- `kiln run` does not consult `Decide`, so the owner can always retry.
- `kiln status` shows the two readings; `kiln doctor` lists stopped commits.

Three because the backoff spaces them 15 and 30 minutes apart: three quiet
starts followed by the same overload is the gate, not a coincidence, and it
costs about an hour instead of a day of slots.

### Consequences

- A gate like lexora's costs three runs, not twenty, and its check says what
  to change. Its parallelism cap is a repository change (lexora#62).
- A sound commit on a machine busy with other work is retried as before.
- Bad luck three times in a row (other work starting with each gate) stops a
  commit wrongly. The check and doctor say how to retry it by hand.
- A cap that lives in the repository, not in the pipeline, needs a new
  commit to take effect, which resets the count anyway.

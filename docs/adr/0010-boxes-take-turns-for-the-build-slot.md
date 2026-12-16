# ADR 0010: Boxes take turns for the build slot

- Status: proposed (2026-12-16)
- Deciders: owner
- Issue: #217 (milestone Throughput, #190). Builds on #182 (#197) and #180 (#209).

## Context

On 2026-12-16, between about 07:40 and 10:00, the devatlas box held the
machine's single build slot (`~/Library/Caches/kiln/slots/0`) for one pull
request after another. Meanwhile netrun deferred PR #158 28 times and lexora
deferred `main`. A box with a backlog kept the slot across consecutive runs.

The boxes then ran kiln v0.14.2, which has neither the build queue (#197) nor
the kept places (#209). Upgrading them is necessary, but it is not enough.
Main still lets the same box build back to back in two ways:

1. **A deferred box is not in line when the slot frees.** A box's tick waits
   `DefaultSlotWait` (15 min), keeps its place as a reservation and is gone
   until its next tick. On that machine 15 of 16 boxes tick every 30 minutes
   (launchd `StartInterval` 1800) and one every 5 minutes, which is
   `kiln box install`'s default `--every`. A reservation holds nobody up. So
   the box holding the slot finishes, joins for its next pull request, sees
   nobody *waiting*, and takes the slot again within milliseconds. A deferred
   box only gets a turn if one of its ticks happens to be waiting at the
   moment of hand-off.
2. **The holder's backlog is renumbered when its build starts.** `Start`
   moves the repository's other reservations to the back at that moment. A
   box that arrives during the build lands behind the holder's next pull
   request, which lets one more back-to-back build through.

## Decision

The queue remembers which repository's build started last: the box that just
had its turn. `.turn` in the queue directory holds that repository's hash,
written by `Start` under the queue's lock. A build that is not keyed takes no
turn.

- **Ordering.** Within a priority, every place of the box that just built goes
  behind every other box's place, whatever the numbers say. Priority still
  comes first: a box's default branch goes ahead of another box's pull
  request.
- **Hand-off.** The box that just built also waits for another box's
  reservation until that box is due back. No other build waits for a
  reservation.
  - **A box that knows its interval says when it is due back.** A tick knows
    its interval from `KILN_TICK_EVERY`, which `kiln box install` writes into
    the unit from `--every`, or from `kiln watch --every`. Its places carry
    `due=`, the tick's start plus the interval. A reservation is waited for
    until `due` plus `HandoffSlack` (5 min), which covers a slow fetch and a
    tick launchd starts late (Background QoS, sleep). `due` is capped at
    `HandoffMax` (30 min) after the place was kept.
  - **Other boxes get a fixed grace.** A reservation without `due`, from a box
    installed before this change, is waited for `HandoffGrace` after it was
    kept: `DefaultSlotWait` plus the slack, 20 minutes. Such a box on a
    30-minute interval that ticks at T keeps its place at about T+15m+δ (δ is
    its fetch) and asks again at about T+30m+δ'. The time from its keep to its
    return is 15m + (δ' − δ) plus any launchd lateness, which is a tie with a
    15-minute grace and is covered by the 5-minute slack.
- **No starvation.** The yield ends as soon as another box's build starts:
  that box has the turn now. A box that never comes back holds the slot idle
  for at most `due` + slack (≤ 35 min), or the grace (20 min), counted from
  when that box kept its place, which is before the slot was released. If the
  yielding build's own slot wait (15 min) runs out first, it defers like any
  other build and keeps its place. Once the deferred box has built, the
  yielding box is no longer the one that built last.
- **The turn is advisory.** A `.turn` that cannot be written, or reads as
  anything other than a repository hash, names nobody. `Start` still moves the
  repository's reservations and reports the error, which the gate logs.

## Alternatives considered

- **Release the slot between jobs (#217's suggestion).** Main already does
  this. The slot is per job (`watch.admit`), and the race is the re-acquire.
- **Only reorder waiting places (fix 2 alone).** This does not help a box that
  is between ticks, which is the case that was seen.
- **A grace counted from the reservation only (this PR's first version, 15
  min).** For 30-minute boxes it ran out just as the deferred box came back,
  so the holder took the slot again after up to 15 minutes of idle slot. That
  is worse than main. The box's own due time fixes it at the source.
- **Round-robin by least-recently-served repository for the whole line.** This
  is fairer with many boxes, but it needs per-repository history and changes
  the order every box sees. A single "who built last" rule gives two boxes
  strict alternation and bounds a third box's wait to about two turns. Revisit
  it with the parallel slots of #190 step 2.
- **Make deferred ticks wait longer, or tick more often.** This changes live
  box settings, and it still leaves a gap.

## Consequences

- A box with a backlog builds one pull request, then lets every box that
  waited, or deferred during that build, go first. With two boxes, builds
  alternate.
- When a deferred box does not come back, for example because its pull
  request closed or its job is now backed off, the slot can sit idle until
  that box was due. This is the price of fairness to a box that is not in
  line.
- Boxes pick up `KILN_TICK_EVERY` only when they are reinstalled with
  `kiln box install`. Until then their reservations use the 20-minute grace.
- **A stale turn costs at most one bounded yield.** `.turn` can keep naming a
  repository that no longer built last in two cases: `Start` could not take
  the queue's lock (its 10-second bound or its context), or the last build
  came from an older, queue-aware kiln that never writes `.turn`. The named
  repository then yields for no reason, bounded as above, until a build
  records a turn again.
- Kiln versions before the queue (#197) do not read `.turn` or the queue.
  Fairness holds once every box on the machine runs a release with this
  change.

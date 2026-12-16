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
   `DefaultSlotWait` (15 min) and then keeps its place as a reservation until
   its next tick, up to half an hour later on the default interval. A
   reservation holds nobody up. So the box holding the slot finishes, joins
   for its next pull request, sees nobody *waiting*, and takes the slot again
   within milliseconds. A deferred box only gets a turn if one of its ticks
   happens to be waiting at the moment of hand-off.
2. **The holder's backlog is renumbered when its build starts.** `Start`
   moves the repository's other reservations to the back at that moment. A
   box that arrives during the build lands behind the holder's next pull
   request, which lets one more back-to-back build through.

## Decision

The queue remembers which repository's build started last: the box that just
had its turn. `.turn` in the queue directory holds that repository's hash,
written by `Start` under the queue's lock.

- **Ordering.** Within a priority, every place of the box that just built goes
  behind every other box's place, whatever the numbers say. Priority still
  comes first: a box's default branch goes ahead of another box's pull
  request.
- **Hand-off.** The box that just built also waits for another box's
  reservation kept in the last `HandoffGrace` (15 minutes). That is a box that
  found the machine full and is due back at its next tick. No other build
  waits for a reservation, so the slot is held idle only to give a turn back.
- **No starvation.** The yield ends as soon as another box's build starts:
  that box has the turn now. The wait for a box that does not come back is
  bounded by `HandoffGrace`, counted from when that box kept its place, which
  is before the slot was released. The grace is no longer than
  `DefaultSlotWait`, so the yielding build never defers on its own wait first.

`HandoffGrace` covers the gap of a box on the default half-hour interval that
waited `DefaultSlotWait` in its tick. Boxes on shorter intervals come back
sooner and waste less.

## Alternatives considered

- **Release the slot between jobs (#217's suggestion).** Main already does
  this. The slot is per job (`watch.admit`), and the race is the re-acquire.
- **Only reorder waiting places (fix 2 alone).** This does not help a box that
  is between ticks, which is the case that was seen.
- **Round-robin by least-recently-served repository for the whole line.** This
  is fairer with many boxes, but it needs per-repository history and changes
  the order every box sees. A single "who built last" rule gives two boxes
  strict alternation and bounds a third box's wait to about two turns. Revisit
  it with the parallel slots of #190 step 2.
- **Make deferred ticks wait longer, or tick more often.** This changes live
  box settings, and it still leaves a gap.
- **A configurable grace (environment variable).** Every box must agree on it,
  so it would be one more setting to keep in step. A constant can be revisited
  with measurements from #192.

## Consequences

- A box with a backlog builds one pull request, then lets every box that
  waited, or deferred during that build, go first. With two boxes, builds
  alternate.
- When the box that deferred does not come back, for example because its pull
  request closed, the slot can sit idle for up to 15 minutes from that box's
  deferral. This is the price of fairness to a box that is not in line.
- Older kiln versions do not read `.turn`. Fairness holds once every box on
  the machine runs a release with this change, which is the same condition as
  #197's queue.

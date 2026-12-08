# External trial: what the owner runs (priority 5)

Three developers outside klarlabs try kiln with the README and nothing else.
Exit (`docs/strategy.md`): **at least 2 of 3 finish unassisted within the
time target**, every blocker is filed and triaged, and each says, in their own
words, whether they would keep it running. Feature work beyond reliability and
verification waits for this.

This folder is the kit:

| File | For |
|---|---|
| [`participant-guide.md`](participant-guide.md) | send to each participant before the session |
| [`tasks.md`](tasks.md) | the three tasks, one per participant, with start and stop conditions |
| [`record.csv`](record.csv) | one row per participant; fill during and right after the session |
| [`.github/ISSUE_TEMPLATE/trial-blocker.yml`](../../.github/ISSUE_TEMPLATE/trial-blocker.yml) | one issue per blocker |

## Before the first session

- [x] **Release first: 0.11.0.** Released 2026-12-08
      ([v0.11.0](https://github.com/klarlabs-studio/kiln/releases/tag/v0.11.0),
      tag on 002980d; the Homebrew cask is at 0.11.0). Participants install
      with Homebrew, so they get the last tagged release, and 0.11.0 carries
      the onboarding fixes of priority 2 and 3 (#104, #105); a trial on 0.10.0
      would re-measure friction already fixed, including a red first
      `kiln run` on a fresh repository. Still check `kiln version` says 0.11.0
      or later at the start of each session.
- [ ] Run `scripts/onboarding-measure.sh go` and `… container` against the
      released binary (`KILN=$(which kiln)`), so a failure on the day is the
      participant's finding and not a broken release.
- [ ] Check the Task 1 image still resolves:
      `crane digest ghcr.io/actions/actions-runner@sha256:6d0b2d80…` (full
      digest in `tasks.md`). If GHCR dropped it, swap in any image attested by
      `actions/attest-build-provenance` and update the policy.
- [ ] Decide recording: screen and audio with consent, or the observer's notes
      only. Either way, ask participants to hide tokens; never record a token.

## Recruiting

Three developers who build and ship services, have not used kiln, warden or
RollOps, and are not klarlabs people. One task each (see `tasks.md`):

| Participant | Task | Profile |
|---|---|---|
| P1 | Task 1, verify | builds with GitHub Actions or another CI; the "builds elsewhere" team |
| P2 | Task 2, Go service | runs a private Go service on GitHub |
| P3 | Task 3, container app | ships a containerized app (any language) |

Each needs: macOS or Linux, Homebrew, Docker (P3), a GitHub account with a
private repository they may add a pipeline to (P2, P3), and 60 minutes.

## Running a session

1. Send `participant-guide.md` the day before. Nothing else: no walkthrough,
   no slides.
2. Start the clock when they open the README. Ask them to think aloud.
3. **Do not help.** If they ask, answer "what would you do if I were not
   here?" Any help, including a hint, a link or confirming a guess, makes the
   run *assisted*; write down exactly what was said and when.
4. Note every **blocker**: anything that stopped progress for more than a
   minute, or that they worked around. For each, record the time, what they
   saw (the exact message), whether the message named the fix, and how it
   ended.
5. Stop the clock at the task's outcome, at the time limit, or when they give
   up. Do not extend the limit.
6. Afterwards ask the closing questions in `tasks.md` and write the answers
   verbatim.

## Measures

Per participant (`record.csv`):

- **Outcome reached** (yes/no) and **time to outcome** in minutes, against the
  target: Task 1 ≤ 5, Task 2 ≤ 15, Task 3 ≤ 30.
- **Unassisted** (yes/no). A run is unassisted only if nobody helped at all.
- **Blockers**: count, and how many showed a message that named the fix. The
  strategy's target for messages is 100%.
- **Pages beyond the README** they opened (docs, source, search results).
- **Source edits to kiln**: target 0.
- **Undocumented steps**: things they had to do that no doc told them, target 0.
- **Would keep it running**: their answer, verbatim, and the reason.

Pass: ≥ 2 of 3 rows with outcome reached, unassisted, within target.

## Afterwards

- File every blocker with the issue template, label `trial`, within a day.
- Triage each one: *fix* (with the priority it belongs to), *docs*, or
  *won't fix* with a reason. The exit needs every blocker triaged, not fixed.
- Add a dated file to `docs/evidence/` with the three rows, the blockers and
  the verbatim answers, and update the priority 5 status in `strategy.md`.

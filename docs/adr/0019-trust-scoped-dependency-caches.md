# ADR 0019: Trust-scoped dependency and build caches

- Status: **Proposed**, for the owner's decision. Nothing is built.
- Deciders: owner
- Issue: #195 (phase 2 of #190, step 3)

## Recommendation, in plain words

**Don't build #195 as proposed yet, and not before the boxes have their own users (#295).** Its design, where pull-request runs read the trusted cache read-only, needs two guarantees no box has today:
1. **A run without secrets that can't write the trusted cache.** Linux has this: Landlock already makes the trusted Go cache read-only to such runs. **macOS doesn't**, because every run of a box has the same uid and nothing confines it. A user per box (ADR 0017, #295) doesn't change that: it separates boxes from each other, not a box's trusted runs from its untrusted ones.
2. **A container cache an untrusted gate can't write.** No platform has this while a gate can reach the Docker daemon (B2-E2). The gate can mount the cache volume read-write itself. That's exactly the case the issue wants to speed up: netrun's Linux test in a container.

Built today, the cache would be read-only only on paper, on macOS and for containers. And it would feed release builds, which are signed. Before #295 every box shares the operator's uid, so one poisoned entry could reach every box's releases.

**What I'd do instead, in this order:**
1. **Close a gap that exists today (a security fix, not speed).** On macOS, a run without secrets keeps the box user's `HOME`. So it already shares Go's module cache (`~/go/pkg/mod`), Cargo's registry (`~/.cargo/registry`) and npm's cache with the trusted runs that build releases.
   - Go and Cargo check a download's hash when they fetch it, not every time a build reads the unpacked files.
   - Linux doesn't have this gap: its confinement points `HOME`, `GOPATH`, `GOMODCACHE` and the XDG directories at a per-run scratch (`execx/confine.go`).
   - The fix is to point them at a scratch on macOS too, for runs without secrets. It needs its own issue; I read this from the code and haven't demonstrated it on a box.
2. **Measure before caching.** Once warden v0.49.0 is on the boxes, `kiln status --stats --steps` (#331) shows how much of netrun's gate is downloads, compiling and testing. No cache is worth its risk without that number (netrun#139).
3. **Only if the numbers show it pays,** take **option B** below. It extends today's two-tier Go cache to the dependency caches of builds that run on the host: trusted runs use a trusted tier, runs without secrets use their own tier, and the two never cross. Linux first, where it's enforced. Containers stay cold.

## Context

**What is cached today:**
- **Go's build cache, in two tiers per box (#152, #157):** a trusted one for runs with secrets, and an untrusted one shared by runs without secrets (fork pull requests, same-repo pull requests, scrubbed tasks). Boot claims both or neither, so an untrusted run never falls back to the trusted tier (threat model B2-T1).
- **On Linux,** a run without secrets is confined by Landlock. It may write its worktree, the untrusted Go cache and a per-run scratch, which becomes `HOME`, `TMPDIR` and the XDG directories. Its module and dependency caches therefore start empty every run.
- **On macOS,** nothing confines such a run, and it keeps the box user's `HOME`. See the gap above.
- **Containers** start cold, by design.

**Who can reach what:**
- A fork's run needs a maintainer's approval of its head (#149).
- Same-repo pull requests run without secrets, but their authors can write to the repository.
- Every box still runs as the operator (#295). ADR 0017's user per box is accepted, and its migration is the owner's.

**What #195 asks for:** trusted runs write dependency caches (Cargo registry and git, Go modules, npm) and optionally build caches. Pull-request runs mount the latest trusted cache read-only. Caches are keyed by target, toolchain, lockfile hash and trust level, evicted by age and size within `KILN_MIN_FREE_GB`, and opted into per repository in the trusted pipeline. A hit is never proof: the gate runs every step.

## Options

**A. Status quo:** only Go's build cache, in two tiers.
- Nothing to build, no new trust boundary.
- Pull-request runs stay cold for dependencies on Linux.
- The macOS gap above stays until it's fixed on its own.

**B. Two tiers for host dependency caches, never crossing.** A per-repository opt-in in the trusted pipeline names the caches (`go-mod`, `cargo`, `npm`).
- **Tiers:** trusted runs read and write a trusted tier; runs without secrets read and write an untrusted tier, shared among them as the Go cache is today.
- **Keys:** the trust level, the tool and the toolchain. The lockfile isn't in the key: the tools key their own entries by version and hash.
- **Eviction:** by age and size, within `KILN_MIN_FREE_GB`.
- **Enforcement on Linux:** Landlock already denies untrusted runs the trusted tier. They're given the untrusted tier the way the untrusted Go cache is given today.
- **On macOS:** not enforced while a box's runs share a uid, so off there, or on only after a separate uid for untrusted runs.
- **What it buys:** pull-request runs warm from earlier pull-request runs, and trusted runs from trusted runs.
- **What it risks:** one pull request can poison another pull request's untrusted results. That's the same class as the untrusted Go cache today. An untrusted run's proof is never signed with the box's key, so it can't be lent to a trusted commit.

**C. #195's design: untrusted runs read the trusted tier read-only.**
- The best hit rate, because pull requests warm from `main`.
- **Enforceable only on Linux, and only for host builds.** On macOS, read-only needs a uid the untrusted run doesn't have, which ADR 0017 doesn't give it. For containers, see D.
- **A new path into release builds:** anything a trusted run writes is read by untrusted runs, which is harmless. But the reverse has to be impossible, and on macOS it isn't.

**D. Container caches** (BuildKit cache mounts, named volumes):
- The win #195 names: netrun's Linux test.
- **Not enforceable while a gate can talk to the Docker daemon** (B2-E2). The gate can run its own container with the volume mounted read-write.
- It needs the daemon out of an untrusted gate's reach first: a rootless daemon per trust level, or no Docker for untrusted runs. Neither exists.

## Decision

None yet; for the owner. Proposed:
1. **Now:** option A, plus a separate issue for the macOS gap: runs without secrets get a scratch `HOME`, `GOPATH`, `GOMODCACHE`, `CARGO_HOME` and npm cache, as Linux's confinement gives them.
2. **After the netrun#139 baseline:** option B on Linux, if downloads are a measured share of the gate worth the code.
3. **C and D:** not without a separate uid for untrusted runs (C on macOS), and a Docker daemon an untrusted gate can't reach (D). Each would be its own ADR.

## Consequences

- **With A:** nothing changes for speed. The macOS fix makes pull-request runs there as cold as on Linux: slower, but no longer sharing a writable cache with release builds.
- **With B:** a threat-model row beside B2-T1 for the dependency tiers, with the same split, the same "both or neither" boot claim, and the same per-box separation.

## Tests B would need (from #195's acceptance)

- A run without secrets can't write the trusted tier: on Linux, a real Landlock test that tries and fails.
- A trusted run never reads the untrusted tier, and boot claims both tiers or neither.
- Removing a cache changes only time, not results: the same gate with and without it gives the same verdict.
- Measured before and after on netrun's Linux test.

Review only for concrete correctness defects introduced by the changed code: wrong results, unhandled errors, broken invariants, resource leaks, concurrency hazards, and security flaws. Ignore style and speculative risks. Cite the changed line for every finding. Return no findings when no actionable defect is evident. Do not edit files or run commands.

kiln builds, signs and publishes what other people run. It runs code from pull requests it does not trust on the machine that also holds release credentials. Treat the repository being built, its configuration, file names, links, branch names, pull request text and everything a run writes as attacker-controlled. For each changed line that handles such input, ask who controls the value and what it can decide. Report a finding when the change lets it:
- reach a credential, a signing key, or a directory, cache or setting that a trusted run reads later;
- make a build, a gate or a verification count as passed when it failed, was skipped, or could not be decided;
- have something other than the verified commit built, signed or published;
- write, link, read or delete outside the run's own directory, including through a symbolic link or named pipe created earlier;
- loosen confinement or a policy without saying so, or keep going when confinement is not available;
- outlive its run: a process, container, timer or file nothing cleans up;
- put a secret or raw command output into a log, a status or a pull request.

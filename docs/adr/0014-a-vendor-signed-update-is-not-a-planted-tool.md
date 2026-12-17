# ADR 0014: A vendor-signed update is not a planted tool

- Status: proposed (2026-12-17); revised the same day after two security
  reviews
- Deciders: owner
- Issue: #224 (relaxes part of #167, threat model B2-E6; revisits the
  code-signature alternative ADR 0007 set aside)

## Context

The tool guard (#167, [B2-E6](../threat-model.md)) records every entry of
every `PATH` directory the box user can write when a run without secrets
starts. While any entry is new or different, trusted runs on every box
refuse. ADR 0007 let through a symlink that is re-created but points at the
same, untouched file. It did not let through a real update, where the target
changes.

Vendor tools update themselves, and three updates overlapped untrusted runs
in two days:

| When (local) | Tool | Path | Signed by |
|---|---|---|---|
| 2026-12-16 22:51 | Claude Code 2.1.349 → 2.1.350 | `~/.local/bin/claude` → `versions/2.1.350` | Developer ID Application: Anthropic PBC (`Q6L2SF6YDW`), `com.anthropic.claude-code` |
| 2026-12-17 11:49 | Ollama.app | `/usr/local/bin/ollama` → `Ollama.app/…/ollama` | Infra Technologies, Inc (`3MU9H2V9Y9`), `ai.ollama.ollama` |
| 2026-12-17 ~11:50 | Docker Desktop 4.103.0 | `~/.docker/bin/*`, re-linked | Docker Inc (`9BNSXJN65R`), `docker`, `docker-compose`, … |

Each time, all 16 boxes refused trusted runs until an operator ran
`kiln box ack-tools`. The first time, no `warden/gate` was posted for about
2 hours and the merge train stalled.

### What the first draft got wrong

The first version of this change ran `codesign --verify --strict` on the
*path* of the new file, then checked with `lstat` that the path still
looked the same. A review reproduced the attack with the real codesign:
codesign was started on a genuine Claude binary, and 150 ms later
`mv d/v d/v.real; mkdir d/v` put a script under the same path. codesign
exited 0. A clone of `claude` with 4 bytes changed, and its code directory
intact, was accepted that way and recorded as the baseline. A rename of a
parent directory does not show up in an `lstat` of the path.

The decision below closes that hole, and also the reverse case the review's
fix alone would leave open. Pinning only codesign to a cdhash does not help
against a clone whose *code directory* is genuine. The clone and the genuine
binary have the same cdhash, so showing codesign the genuine one and putting
the clone back afterwards would still pass. The guard therefore checks the
code itself, from the descriptor it pinned.

## Decision

### 1. When a changed binary is a vendor update

A recorded path whose file changed (`compare` says `changedFile`) passes as
a **vendor update** only when every step below holds. If any step fails, it
is a change, as before, and the warning says which step failed:

1. **The operator trusts the team.** The record names a signer for the path
   (the Developer ID team and identifier of the recorded file, see §3), and
   that team is in `KILN_TOOLGUARD_VENDOR_TEAMS`. The list is empty by
   default, which keeps today's behaviour: every change refuses.
2. **One file, pinned.** The file the path runs now (the path itself, or
   what a link resolves to) is opened once with
   `O_RDONLY|O_NONBLOCK|O_CLOEXEC|O_NOFOLLOW`. Its `fstat` must equal the
   fingerprint just taken (device, inode, size, mtime, ctime, mode).
   `O_NONBLOCK` means a FIFO swapped in cannot hang the guard, and anything
   that is not a regular file is refused.
3. **The code matches its code directory.** From that descriptor, the guard
   reads the slice this machine runs. That is the one slice of the host's
   CPU type in a universal binary, or the only slice, which Rosetta runs.
   A universal binary with **more than one slice of the host's CPU type**
   (arm64 and arm64e, x86_64 and x86_64h) is refused (see "Why one slice"
   below). Only page sizes of 4 to 64 KiB (shift 12 to 16) are read, and
   hashing checks the context before every page. For every code directory
   in that slice (the primary and any alternates), the guard hashes every
   code page and every embedded sealed blob (requirements, entitlements,
   DER entitlements, and the launch and library constraints of slots 8 to
   11) and compares each with its slot. The
   cdhash of each code directory is its own hash type's digest, truncated to
   20 bytes. After this step, a cdhash vouches for the bytes the guard read,
   not only for the code directory. SHA-1 code directories are skipped,
   because SHA-1 is broken for this purpose and the kernel validates with
   the strongest code directory anyway. A binary with nothing stronger than
   SHA-1 is not vouched for. The three vendors carry SHA-256 only.
4. **The same vendor, hardened.** The code directories name the recorded
   team and identifier. They are neither ad hoc nor linker-signed, and they
   carry the **hardened runtime** flag (`CS_RUNTIME`, `0x10000`). With the
   hardened runtime, library validation and the dyld restrictions apply.
   Without it, an older build of the same team could load `@rpath` dylibs
   from a directory the attacker controls.
5. **No downgrade of an app bundle.** If the recorded file was an app
   bundle's main executable (`<name>.app/Contents/MacOS/<exe>`), the new one
   must be one too. Its `Contents/Info.plist` is read once, and every code
   directory must seal those exact bytes in slot −1. Its
   `CFBundleShortVersionString` must then be a dotted number not lower than
   the recorded one. An unreadable, unsealed or non-numeric version refuses.
6. **codesign agrees, about that code.** `/usr/bin/codesign --verify
   --strict --check-notarization -a <arch> -R=<requirement>` runs on the
   file, where the requirement is:

   ```
   anchor apple generic
   and certificate 1[field.1.2.840.113635.100.6.2.6] exists      (Developer ID CA)
   and certificate leaf[field.1.2.840.113635.100.6.1.13] exists  (Developer ID Application)
   and certificate leaf[subject.OU] = "<team>"
   and identifier "<identifier>"
   and notarized
   and (cdhash H"<cdhash 1>" or cdhash H"<cdhash 2>" …)   (the code directories of step 3)
   ```

   Whatever codesign reads under the path, even after a swap, must carry one
   of the code directories the guard checked the pinned bytes against. That
   code directory must also be Apple-issued Developer ID, of the team and
   identifier, and notarized. `-a` names the exact architecture of the
   slice the guard read (`arm64`, `arm64e`, `x86_64` or `x86_64h`; any other
   subtype is refused). Without `-a`, codesign checks every slice of a
   universal binary against the requirement. Pinning the other slices'
   cdhashes too (OR-ing every slice) would accept a file whose only genuine
   slice is one this machine does not run.

   **Why one slice.** `codesign -a` selects the *best-matching* slice, not
   an exact one: `-a x86_64h` and `-a arm64` both pass on `/usr/bin/true`,
   which has neither slice. The kernel grades slices too, and prefers
   arm64e over arm64 on Apple silicon and x86_64h over x86_64 on Intel.
   The second review built a universal binary from Claude Code's genuine
   arm64 slice and a linker-signed arm64e slice. The guard checked the
   genuine slice, `codesign -a arm64` passed with the genuine cdhash, and
   the kernel ran the arm64e slice. With only one slice of the host's CPU
   type, the guard, codesign and the kernel can only pick that slice. The
   rule refuses Apple's own `/usr/bin/true`, which has two arm64e slices,
   but no vendor binary seen here: Claude Code and Docker are thin arm64,
   and Ollama is x86_64 + arm64. Kernel-style grading would follow
   `execve`'s private preferences, which a parser can get wrong, so the
   guard does not attempt it.
7. **Nothing moved.** Afterwards the descriptor's `fstat` is unchanged and
   the path's fingerprint is the one taken before. A path re-pointed while
   codesign ran is refused.

Steps 2 to 7 run under one deadline of three minutes, whatever the
caller's context. The engine finishes a run's watch with a context that is
not cancelled with the run, so a cancelled run still finishes its watch.

An accepted update is logged at info, with the path, file, **team**,
identifier, version and cdhash
(`toolguard: vendor update, not a plant: …`). It is then recorded in place
of the old file, with the **verified** signer (from the code directories of
step 3, not the unverified parse of §3) and an `update` stamp: team,
identifier, version, cdhash and time. The signature is checked once, and the
new binary is the baseline from then on. `kiln box ack-tools` and
`kiln box status` list the stamped updates (see §5).

**Why the Developer ID anchor and not "valid and same team".** `codesign`
takes `TeamIdentifier` from the leaf certificate's OU. A self-signed
certificate can put any team in its OU, and `--verify --strict` alone
passes on a self-signed signature. The anchor and the two Developer ID
certificate extensions make Apple's issuance part of the check.

**Why `/usr/bin/codesign` and never `PATH`.** The directories the guard
watches are on `PATH`, ahead of `/usr/bin`.

### 2. Notarization and revocation: what codesign does and does not promise

- **Notarization.** The requirement contains `notarized`, and
  `--check-notarization` makes codesign ask Apple's notarization service
  online instead of relying on a stapled or cached ticket. A ticket Apple
  has revoked, as it does for notarized malware, therefore fails.
  Measured against the three vendors: the requirement passes, and the whole
  check takes 0.1 to 1.1 s. Not tested: a box that is offline or cannot
  reach Apple. What `notarized` concludes then is up to codesign. If it
  refuses, the guard blocks, as before. If it falls back to a local ticket,
  a revocation is seen only once the box is online again.
- **Certificate revocation.** codesign checks the Developer ID certificate
  chain under the system's default revocation policy. That policy consults
  revocation information when it can reach it, and does not fail when it
  cannot (soft fail). A revoked Developer ID certificate is therefore caught
  online and can pass offline. Apple's usual answer to a compromised
  Developer ID is to revoke its notarization tickets as well, and the online
  notarization check catches that.
- **What a pass does not promise.** It does not say the binary is the
  *latest* version, or that it is free of bugs. Neither does it vouch for
  files the binary loads from beside itself that its signature does not
  seal. See the residuals.

### 3. The record names the signer, read without codesign

Running `codesign` on every recorded entry is too slow: 7 s for the 910
entries of `/opt/homebrew/bin` on every untrusted run. When it records, the
guard reads the team, identifier and flags from the code directory, and for
an app bundle the sealed version. It does not hash the pages. That takes
0.23 s for 911 files. Reads open the file the way step 2 does, non-blocking
and without following links, and stay within fixed bounds, because the box
user writes these files.

The recorded signer is **not verified**, and it does not need to be. It
only chooses the team and identifier that a *replacement* is verified
against, which must also be a team the operator trusts. A record that names
the wrong signer can at most let in a genuine, notarized, hardened binary of
that trusted team and identifier. That is the same result as rewriting the
record (see the residuals).

The guard talks to codesign through `Verifier`, an interface
(`Verify(ctx, path, arch, requirement)`). The code-directory parsing,
page and blob checks and cdhash computation are pure Go and run for real in
every test, on fixtures in codesign's format. Only codesign is faked. The
fake evaluates the requirement it is given clause by clause, so removing a
clause from `requirement()` turns a test red. Two integration tests run the
real codesign:

- `/usr/bin/true`: its Apple signature fails the Developer ID requirement
  with exit 3, which shows the requirement parses. The test also covers an
  unsigned file and an ad-hoc copy.
- A positive test on a hardened Developer ID binary found in
  `/Applications`, once thin or any and once universal. It skips when there
  is none. The genuine binary passes the exact requirement. The same binary
  with another identifier fails. A copy with one code byte changed fails
  both the guard's own check and codesign.

### 4. Migration: records without signers refuse, as before

A record written by an earlier kiln has no `signer` field, so its entries
unmarshal with a nil signer. A changed binary then refuses, as it did. The
record gets signers when it is re-taken, either by the next untrusted run or
by `kiln box ack-tools`. A test pins this:
`TestARecordWithoutSignersRefusesAnUpdate`.

### 5. Operator control and visibility

- **Allowlist.** `KILN_TOOLGUARD_VENDOR_TEAMS` holds team IDs, separated by
  commas. Each one is validated as ten capital letters or digits, and an
  invalid list fails boot. `kiln box install --trust-vendor-team TEAMID`
  (repeatable) writes the list into the schedule and keeps any list the
  installing shell already carries. Empty is the default and blocks as
  today.
- **Shared records.** Records are shared by every box, so a box that trusts
  a team writes the accepted update into a record other boxes read. Each
  accepted fingerprint therefore carries its `update` stamp. A box whose
  operator did not name that team treats the path as changed, and refuses.
  Test: `TestABoxThatDoesNotTrustTheTeamRefusesAnUpdateAnotherAccepted`.
- **Visibility.** `kiln box ack-tools` and `kiln box status` list every
  stamped update: record, path, file, team, identifier, version, cdhash
  and time. An update stays listed until the record is taken again.

### 6. Writing the record from a check

Every box checks every record, so a trusted run's check now also writes one.
Three things keep that safe:

- a record is written whole, through a temporary file and a rename;
- every write takes an exclusive `flock` on `<record>.lock`. It tries
  without blocking for up to 30 s, then refuses. The lock file is in a
  directory an untrusted run can write, and a process it left behind could
  hold the lock for ever. A refused write fails the check, so trusted runs
  refuse rather than hang;
- a check that accepted an update reads the record again under that lock. A
  record re-taken since (it has another start time or repository) is left
  alone, and only paths still recorded as they were are replaced.

## Threat model

The attacker is a fork's gate, running as the box user, and possibly a
process it left behind (B2-E6). It wants a trusted run to execute its own
bytes.

| Attempt | Outcome | Test |
|---|---|---|
| Point the link at an unsigned binary | no signature: refused | `TestAChangeThatIsNotTheSameVendorsSignedBinaryStillRefuses/unsigned` |
| …at an ad-hoc signed one (what a gate can make) | ad hoc: refused | `…/ad-hoc_signed` |
| …at another vendor's genuine binary | team differs: refused | `…/signed_by_another_team` |
| …at another genuine program of the same vendor | identifier differs: refused | `…/signed_by_the_same_team_under_another_identifier` |
| A self-signed certificate with the vendor's team in its OU | not Apple Developer ID: refused | `…/naming_the_team_without_its_Developer_ID_signature` |
| A genuine binary that is not notarized | refused | `…/genuine,_but_not_notarized` |
| A genuine binary without the hardened runtime (an old build) | refused | `…/genuine,_but_without_the_hardened_runtime` |
| A clone of a genuine update with code bytes changed, code directory intact | pages do not match: refused | `…/a_clone_of_a_genuine_update_with_its_code_changed`, `TestInspectChecksTheCodeAgainstItsCodeDirectory` |
| …and the genuine binary shown to codesign by renaming a parent directory, the clone put back afterwards | the guard checks the clone's own pages: refused | `TestTheCodeCheckedIsTheCodeThatRuns` |
| A self-consistent forgery, with a genuine binary shown to codesign by renaming a parent directory (the review's attack) | cdhash pin: codesign's file must carry the forgery's code directory: refused | `TestCodesignIsPinnedToTheCodeDirectoryRead` |
| The path re-pointed while codesign runs | the path is read again: refused | `TestThePathIsReadAgainAfterCodesign` |
| A universal binary whose only genuine slice is one this machine does not run | `-a` holds codesign to the host slice: refused | `TestCodesignAcceptsAGenuineDeveloperIDBinary/universal` (without `-a`, a genuine universal binary fails) |
| A universal binary of the vendor's genuine arm64 slice and a linker-signed arm64e slice the kernel prefers, or x86_64 and x86_64h (the second review's attack) | two slices of the host's CPU type: refused | `TestAnUpdateWithASecondSliceTheKernelPrefersRefuses`, `TestAUniversalBinaryWithTwoSlicesOfOneCPUTypeIsRefused`, `TestALipodArm64PlusArm64eBinaryIsRefused` (real `lipo`) |
| A slice with a CPU subtype the guard does not name | refused | `TestTheArchitectureIsTheSlicesExactOne` |
| A page size of 0 (the whole code as one page) or above 64 KiB, to make the guard allocate or read without bound | refused before hashing | `TestOnlyPageSizesFrom4To64KiBAreRead` |
| A launch or library constraint (slots 8 to 11) added or changed outside the seal | refused | `TestLaunchConstraintsAreChecked` |
| A process that takes the record lock and never lets go | the write gives up after 30 s and the check refuses | `TestARecordLockHeldTooLongRefusesInsteadOfHanging` |
| A run cancelled midway | its watch still finishes, under the guard's own deadline | `TestACancelledRunStillFinishesItsToolWatch` |
| A FIFO in place of the binary | opened non-blocking, not regular: refused, no hang | `TestAFIFOInPlaceOfTheBinaryDoesNotHang` |
| An older version of an app bundle (old Claude Code builds stay in `~/.local/share/claude/versions/`) | sealed version lower: refused | `TestABundleIsNotDowngraded` |
| …with an Info.plist edited to claim a newer version | not the sealed plist: refused | `…/with_an_Info.plist_the_seal_does_not_cover` |
| A team the operator did not name, or a box that does not trust the team another box accepted | refused | `TestAnUpdateFromATeamTheOperatorDidNotNameRefuses`, `TestABoxThatDoesNotTrustTheTeamRefusesAnUpdateAnotherAccepted` |
| Rewrite the recorded file, or a signed update, in place | pages do not match: refused | `…/the_recorded_file_rewritten_in_place`, `TestAnAcceptedUpdateIsRecorded` |
| A new name, even signed by the vendor | never recorded: refused | `…/a_new_name,_signed_by_the_vendor` |
| codesign missing or failing | refused, with a warning | `TestAFailedSignatureCheckRefuses` |
| A recorded binary that was unsigned, a record from before #224, or a platform other than macOS | refused | `TestAnUnsignedRecordedBinaryCannotBeUpdated`, `TestARecordWithoutSignersRefusesAnUpdate`, `TestWithoutASignatureCheckAnUpdateRefuses` |
| A team or identifier that cannot be quoted into a requirement | refused before codesign runs | `TestTheRequirementRefusesWhatItCannotQuote` |

Each of these mutations was checked to turn at least one test red:
removing the cdhash clause, the path re-check, the page check, `notarized`,
the hardened-runtime check, the downgrade check, the trust check, the
Developer ID anchor, `-a`, the one-slice rule, the exact subtype, the page
size bound, the launch-constraint check, the lock deadline, or the
uncancelled context for `Finish`.

**Residual: bare Mach-Os are not held to a version.** Docker's CLIs and
Ollama's `ollama` are bare Mach-Os inside an app's `Resources`, and their
signatures seal no version. So a gate can put a *genuine* older release of
the same vendor and identifier there, provided it is notarized and has the
hardened runtime, or a copy of the current one, and it passes. What a
trusted run then executes is code the vendor signed and Apple notarized for
that identity, not the attacker's. A test pins this residual
(`TestAnyGenuineBareBinaryOfTheSameVendorAndIdentifierPasses`) so that
changing it is deliberate. App bundles, Claude Code among them, are held to
their sealed version (§1.5).

**Residual: a relocated genuine binary.** A gate can copy a genuine binary
into a directory it controls and point the link there. The signature covers
the binary, and for a bundle its sealed resources. It does not cover files a
binary loads from beside itself that its signature does not seal: scripts,
data, or, without library validation, dylibs. All three vendors ship the
hardened runtime, which turns on library validation, but Claude Code holds
`com.apple.security.cs.disable-library-validation`. For bundles, the guard
checks the Info.plist seal (slot −1), not each sealed resource (slot −3).
This is the same limit as ADR 0007's "only the file a link resolves to is
fingerprinted". Closing it needs confinement (the Lima VM).

**Residual: check versus exec, and the records.** The window between a
trusted run's check and its exec is unchanged from ADR 0007. So is the
storage: the records in `~/Library/Caches/kiln/toolguard` and the launchd
plist that carries `KILN_TOOLGUARD_VENDOR_TEAMS` are writable by the box
user. A gate could therefore rewrite a record's signer, or add a team to a
plist. Rewriting a signer admits at most genuine, notarized, hardened code
of a trusted team under the identifier it names. Adding a team takes effect
at that box's next start. Like every B2-E6 residual on the shared uid, this
needs confinement to close.

## Consequences

- A Claude Code, Docker Desktop or Ollama self-update, during or after an
  untrusted run, no longer stops boxes whose operator trusts that team. The
  box log, `kiln box ack-tools` and `kiln box status` name the path, team,
  identifier, version and cdhash that were accepted.
- Nothing changes until an operator names a team. Homebrew bottles (ad hoc)
  and `go install` and `cargo install` binaries (unsigned) still stop boxes
  until `kiln box ack-tools`. Only 15 of the 911 entries in
  `/opt/homebrew/bin` are Developer ID signed.
- Accepting an update costs one page check from the pinned descriptor
  (0.16 s for Claude Code's 200 MB) plus one codesign run with an online
  notarization check (0.1 to 1.1 s). After that the record is written.
- Records taken before this change refuse an update until they are
  re-taken.

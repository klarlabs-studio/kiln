# ADR 0012: A vendor-signed update is not a planted tool

- Status: proposed (2026-12-17)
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
2 hours and the merge train stalled. Every new binary passed
`codesign --verify --strict`, with the same team and identifier as the
binary it replaced.

## Decision

### 1. A same-signer update passes, and is recorded

A recorded path whose file changed (`compare` says `changedFile`) passes as
a **vendor update** when all of these hold. Otherwise it is a change, as
before:

- the record names a signer for it: the Developer ID team and signing
  identifier the recorded file's embedded signature named (`Signer` in the
  fingerprint). A file that was unsigned or ad-hoc signed has none, and
  neither does a record taken before this change (see §3);
- the path is a link that resolved whole (`Resolved` set, a regular file at
  the end), or a regular file; and its stat has an inode and a ctime (so the
  portable `stat_other` fallback always refuses);
- the file it runs now names the **same team and identifier** in its
  embedded signature;
- `codesign --verify --strict` passes on that file with the requirement

  ```
  anchor apple generic
  and certificate 1[field.1.2.840.113635.100.6.2.6] exists      (Developer ID CA)
  and certificate leaf[field.1.2.840.113635.100.6.1.13] exists  (Developer ID Application)
  and certificate leaf[subject.OU] = "<team>"
  and identifier "<identifier>"
  ```

- the path's fingerprint after the check equals the one taken before it, so
  the bytes codesign checked are the bytes recorded.

An accepted update is logged at info, with path, file, **team**, identifier
and record (`toolguard: vendor update, not a plant: …`). The new fingerprint
and signer are then written to the record in place of the old ones. Unlike
a relink (ADR 0007), the record is re-taken for that path, so the signature
is checked once and the new binary is the baseline from then on. When the
new binary names the recorded signer but codesign rejects it, or cannot
run, a warning names the path and the reason, and the change refuses.

**Why the Developer ID anchor and not "valid and same team".** `codesign`
takes `TeamIdentifier` from the leaf certificate's OU. A self-signed
certificate can put any team in its OU, and `--verify --strict` alone
passes on a self-signed signature, because it checks the signature against
the designated requirement the signer embedded. The anchor and the two
Developer ID certificate extensions make Apple's issuance part of the
check. Ad-hoc signatures and Apple's own platform binaries fail it (codesign
exit 3, covered by an integration test against `/usr/bin/true`).

**Why `/usr/bin/codesign` and never `PATH`.** The directories the guard
watches are on `PATH`, ahead of `/usr/bin`. A `codesign` resolved through
them could be the plant it is meant to judge.

### 2. The record names the signer, read without codesign

Running `codesign` on every recorded entry is too slow: 7 s for the 910
entries of `/opt/homebrew/bin` on the operator's machine, on every untrusted
run. The guard reads the team and identifier from the binary's embedded code
directory instead: the Mach-O load commands, `LC_CODE_SIGNATURE`, the super
blob, `identOffset` and `teamOffset`. In a universal binary it reads the
slice for this machine's architecture. That takes 0.23 s for the same 911
files. Ad-hoc and linker-signed binaries, files that name no team, and
anything that is not Mach-O are recorded without a signer. Reads are bounded,
because the box user writes these files.

What the record names is **not verified**, and it does not need to be. It
only chooses the team and identifier that a *replacement* must be verified
against. A record that names the wrong signer, either because the recorded
file forged one or because the attacker rewrote the record (see the limits
below), can at most let in a genuine, Apple-issued binary of that team and
identifier.

All of this goes through `Signatures`, an interface (`Signer`, `Verify`) on
the guard. The decision logic is tested with a fixture verifier, whose
signatures are bound to the signed bytes. Only one integration test runs the
real codesign. On every platform but macOS the field is nil, so every change
is still a change.

### 3. Migration: records without signers refuse, as before

A record written by an earlier kiln has no `signer` field. Its entries
unmarshal with a nil signer, and a changed binary refuses as it did. Such a
record gets signers when it is re-taken, either by the next untrusted run or
by `kiln box ack-tools`. A test pins this:
`TestARecordWithoutSignersRefusesAnUpdate`.

### 4. Writing the record from a check

Every box checks every record, so a trusted run's check now also writes one.
Two changes keep that safe:

- a record is written whole, through a temporary file and a rename, so no
  reader ever sees half of one;
- before it writes, the check reads the record again. A record that was
  re-taken since (by a different start time or repository) is left alone,
  and only paths still recorded as they were are replaced.

## Threat model

The attacker is a fork's gate, running as the box user, and possibly a
process it left behind (B2-E6). It wants a trusted run to execute its own
bytes.

| Attempt | Outcome | Test |
|---|---|---|
| Point the link at an unsigned binary | no signer: refused | `TestAChangeThatIsNotTheSameVendorsSignedBinaryStillRefuses/unsigned` |
| …at an ad-hoc signed one (`codesign -s -`, what a gate can make) | no team: refused | `…/ad-hoc_signed` |
| …at another vendor's genuine binary | team differs: refused | `…/signed_by_another_team` |
| …at another genuine program of the same vendor | identifier differs: refused | `…/signed_by_the_same_team_under_another_identifier` |
| A self-signed certificate with the vendor's team in its OU | not Apple-anchored Developer ID: refused | `…/naming_the_team_without_its_Developer_ID_signature`, `TestCodesignChecksARealSignature` |
| Rewrite the recorded file, or the signed update, in place | signature broken: refused | `…/the_recorded_file_rewritten_in_place`, `…/the_new_version_rewritten_after_it_was_signed`, `TestAnAcceptedUpdateIsRecorded` |
| A new name, even signed by the vendor | never recorded: refused | `…/a_new_name,_signed_by_the_vendor` |
| Swap the file while codesign reads it | fingerprint after the check differs: refused | `TestASwapWhileTheSignatureIsCheckedRefuses` |
| codesign missing or failing | refused, with a warning | `TestAFailedSignatureCheckRefuses` |
| A recorded binary that was unsigned | nothing to continue: refused | `TestAnUnsignedRecordedBinaryCannotBeUpdated` |
| A record from before #224 | no signer: refused until re-taken | `TestARecordWithoutSignersRefusesAnUpdate` |
| Not macOS | no signature check: refused | `TestWithoutASignatureCheckAnUpdateRefuses` |
| Team or identifier that cannot be quoted into a requirement | refused before codesign runs | `TestTheRequirementRefusesWhatItCannotQuote` |

**Residual: the rule vouches for the signer, not the version.** A gate can
put a *genuine* binary of the same vendor and identifier there: an older
release with a known vulnerability, or a copy. That passes as an update.
What a trusted run then executes is code the vendor signed and Apple
notarized for that identity, not the attacker's. ADR 0007 rejected a
signature check for this reason, because it was weighing a different case:
there the target had not changed, and file identity proved more. Here the
target has changed, file identity proves nothing, and the alternative is
stopping every box several times a week. A test pins this residual
(`TestAnyGenuineBinaryOfTheSameVendorAndIdentifierPasses`) so that changing
it is deliberate. A minimum-version rule would need versions that the
signature does not carry for a bare Mach-O.

**Residual: a relocated genuine binary.** A gate can copy a genuine binary
into a directory it controls, next to files the binary loads relative to
itself (dylibs, plugins, scripts), and point the link there. The signature
covers the binary, and for a bundle its sealed resources. It does not cover
what a binary without library validation loads from beside it. All three
vendors here ship hardened-runtime binaries, but Claude Code also holds
`com.apple.security.cs.disable-library-validation`. This is the same limit as
ADR 0007's "only the file a link resolves to is fingerprinted", now
reachable by pointing at a copy rather than only by rewriting a sibling. It
needs confinement (the Lima VM) to close.

**Residual: check versus exec, and the records.** These are unchanged from
ADR 0007. A swap after a trusted run's check and back before the next one is
not seen. The records in `~/Library/Caches/kiln/toolguard` are writable by
the box user, so a gate could rewrite a record's signer. Per §2, that can at
most let in a genuine binary of the team it names, under the identifier it
names.

## Consequences

- A Claude Code, Docker Desktop or Ollama self-update during or after an
  untrusted run no longer stops boxes. The box log names the path, team and
  identifier that were accepted.
- Homebrew bottles are ad-hoc signed, and `go install` and `cargo install`
  binaries are unsigned. Updates of those still stop boxes until
  `kiln box ack-tools`, as before. `/opt/homebrew/bin` has 911 entries and
  only 15 of them are Developer ID signed.
- A trusted run's check runs codesign once per accepted update, about 0.1 to
  0.8 s, and writes the record.
- Records taken before this change refuse an update until they are
  re-taken.

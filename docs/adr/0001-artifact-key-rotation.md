# ADR 0001: Artifact-key rotation is a key list on the verifier

- Status: accepted (2026-12-07); proposed the same day under priority 3
- Deciders: owner

## Context

Gate keys already rotate: `KILN_TRUSTED_KEYS` and a policy's `source.keys` are
lists, so an old and a new warden key can overlap. The artifact signing key
could not: kiln signs with one `KILN_COSIGN_KEY`, and `kiln verify` took one
`--key`. Rotating it meant a moment at which every verifier had to switch keys
together with every box, or else either the new artifacts or the old ones
failed. A verifier that fails good artifacts gets switched off, which is worse
than no rotation at all. `docs/strategy.md` names this as the gap a verifier
hits first.

## Decision

Rotation is handled on the **verifying** side, with a list:

- A policy may say `signature.keys: [old.pub, new.pub]` instead of
  `signature.key`. The two are alternatives; both is a load error.
- `kiln verify --key old.pub,new.pub` is the flag form.
- A link (the signature, and separately the provenance) passes if **any**
  listed key verifies it. Every key is tried; the report names the one that
  held, and a failure lists every key that was tried.
- Signing stays one key at a time. A box switches `KILN_COSIGN_KEY` once
  every verifier lists the new key; the old key is removed from the lists once
  nothing it signed is still deployed.

The procedure: (1) add the new public key to every policy, (2) switch the
boxes, (3) wait out the deploy window, (4) remove the old key. The operator's
version is "Rotating the signing key" in `docs/operating.md`.

## Alternatives considered

- **Dual-sign during the overlap** (two `cosign sign` calls per artifact).
  Rejected: doubles the signing and log entries per build for the whole
  window, and a box half-way through a tag would leave some artifacts with one
  signature and some with two.
- **Keyless everywhere.** Rotation disappears, but a self-hosted box has no
  OIDC identity to prove (README, "Signing"), which is the case kiln exists for.
- **A KMS alias that moves.** Works for operators with a KMS and is already
  possible (`KILN_COSIGN_KEY=awskms://alias/…`), but verifiers then trust
  whatever the alias points to, and the moment of rotation is invisible to them.

## Consequences

- A policy with two keys accepts artifacts signed by either for as long as both
  are listed. Leaving an old key in a policy after its private half is
  retired is the operator's risk; the report names the key that held so the
  last use of the old one is visible.
- RollOps' apply-time check (`ROLLOPS_COSIGN_KEY`) still takes one key. The
  same list belongs there; that is a RollOps change, not made here.

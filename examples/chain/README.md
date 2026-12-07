# Warden → Kiln → RollOps, on one machine

```sh
examples/chain/chain.sh /tmp/chain     # an empty or new directory
```

About 20 seconds once the Go module cache is warm. Everything is local: a
private transparency log and registry (`scripts/local-sigstore.sh`), and a
RollOps CLI built from a pinned commit, run in-process against a SQLite file.
No daemon, no cluster, nothing written to the public Sigstore log.

What it does, in order:

1. warden gates a commit; kiln builds, signs and attests the image;
2. a **registrar** verifies the image with `kiln verify --policy --json` and,
   only on a complete chain, registers the artifact and creates the release in
   RollOps, with the source taken from the provenance that verified. This is
   the design [ADR 0002](../../docs/adr/0002-kiln-rollops-handoff.md) decided
   on in place of the manual admin step, played by a script;
3. a third party verifies the digest back to the commit's warden verdict with
   public material only (`OUT/third-party-transcript.txt`);
4. an image from a commit warden never gated, signed with the same key and
   given a forged kiln provenance, is refused, and the refusal names the link
   (`OUT/ungated-refusal.txt`).

It stops at a release in the catalog. Deploying needs RollOps' kubernetes
driver and a cluster; the DesiredRelease watch that would propose the release
is RollOps' side of ADR 0002.

Requires go, docker, cosign ≥ 3, warden, jq, openssl and curl.

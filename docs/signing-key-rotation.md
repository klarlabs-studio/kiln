# Rotating a repository signing key to post-quantum recipients

This runbook moves a repository's cosign key ([ADR 0012](adr/0012-per-repository-signing-keys-under-sops-and-age.md)) off classic X25519 age recipients (#272).

**Why rotate, not just re-encrypt.** age 1.4 deprecates X25519 recipients because a file encrypted to one can be decrypted once X25519 falls ("harvest now, decrypt later"). The encrypted key is committed, so every copy of the repository's history keeps the classic ciphertext whatever happens to the file later. `kiln signing reencrypt` moves the *file* to post-quantum recipients, but the *key* inside the old ciphertext stays exposed. So the key itself is replaced, and its public half is retired from every verifier. A decrypted old key then signs nothing anyone admits.

**Who runs it.** The owner, on the boxes' Macs and in the verifiers' repositories, after the kiln release that carries #272. Nothing here was run by the PR that added it: no key was generated or committed, no box identity was touched, and no verifier was changed. Every command prints public values only: recipients, fingerprints and paths. Never paste an `AGE-SECRET-KEY-` line or a private key into a terminal that logs, a ticket or a chat.

## 0. Before you start

- [ ] The kiln release with #272 is installed on every signer box. It makes post-quantum identities only, refuses to encrypt to a classic recipient, and warns about a classic file at every publish and in `kiln doctor`.
- [ ] Anyone who opens the file with the sops CLI has sops 3.11 or later, which reads hybrid post-quantum recipients.
- [ ] `kiln doctor` on each signer box names the repository key. A classic one shows `warn … encrypted to classic X25519 recipients`.
- [ ] The verifier inventory below is checked against today's state. It was read on 2026-12-20.

### Verifier inventory

Every place that holds the repository's **public** key, or its fingerprint, and decides whether an artifact is admitted:

| Verifier | Where | Holds | Owner of the change |
|---|---|---|---|
| RollOps per-watch admission key ([RollOps ADR-0013](https://github.com/klarlabs-studio/rollops/blob/main/docs/adr/0013-a-watch-can-trust-its-own-signing-key.md)) | `watch.json` `admissionKeyFile`, a file under `/etc/rollops/watch-keys` (mounted in `deploy/kubernetes/rollopsd-deployment.yaml`) | one public key per watch | RollOps PR, applied by RollOps |
| RollOps default verification key | ConfigMap `rollopsd-cosign`, key `cosign.pub`, read as `ROLLOPS_COSIGN_KEY` (`klarlabs-studio/rollops` `deploy/kubernetes/rollopsd-deployment.yaml`) | one public key | RollOps PR, applied by RollOps |
| vorhut's copy of the RollOps verification key | `klarlabs-studio/vorhut` `deploy/manifests/rollopsd-deployment.yaml`: its own ConfigMap `rollopsd-cosign` (namespace `rollops-system`, key `cosign.pub`, mounted for `ROLLOPS_COSIGN_KEY=/etc/rollops/cosign/cosign.pub`) | one public key | vorhut PR, in step with the RollOps one. Re-applying this manifest with the old key puts the stale key back on the cluster |
| The signer box's pin | `KILN_SIGNING_KEY_FINGERPRINT` in the box's unit (comma-separated list) | fingerprints kiln will sign with | `kiln box install` on the box |
| The repository's own public key | `.kiln/signing/cosign.pub`, used by `kiln verify <image>@<digest> --key …` | one public key | the rotation PR |
| kraftsport-coach (if its releases move to the kiln key; see [signing-migration](signing-migration.md#kraftsport-coach)) | `deploy/cosign-release.pub`, `scripts/verify-release.sh`, `scripts/verify-deployed.sh`, `.rollops/README.md` | its own release key | kraftsport-coach PR |
| Docs that name a key | `docs/signing-migration.md`, `README.md` (`kiln verify --key`) | examples only, no real key | kiln |

These hits were checked and are **not** verifiers of a kiln key: the `cosign verify-blob` and `--certificate-identity` uses in `klarlabs-studio/.github` (`scripts/nox-pin.sh`), bolt, briefkasten, coverctl, mnemos, vitra and warden are keyless, bound to a GitHub Actions workflow identity. rollops' `cosign.pub` and `ROLLOPS_COSIGN_KEY` hits outside the two manifests above are tests with fixture keys, docs and examples. nomi's `dev-keys/nomi-dev.key.pub` is a minisign key. Searches for `COSIGN_PUBLIC_KEY` and `cosign verify --key` found nothing.

kiln's own tests pin **test-only** fixtures (`internal/infrastructure/sopsage/testdata`, fingerprints built in tests), never a real key, so nothing changes there. As of 2026-12-20, an org-wide code search found no committed `.kiln/signing/cosign.key.sops.json` or `cosign.pub` outside kiln's docs and tests, because the ADR 0012 migration is still gated. Re-run the search before each rotation:

```sh
gh search code --owner klarlabs-studio --filename cosign.pub
gh search code --owner klarlabs-studio --filename cosign.key.sops.json
gh search code --owner klarlabs-studio admissionKeyFile
gh search code --owner klarlabs-studio rollopsd-cosign
gh search code --owner klarlabs-studio ROLLOPS_COSIGN_KEY
gh search code --owner klarlabs-studio '"cosign.pub"'
gh search code --owner klarlabs-studio COSIGN_PUBLIC_KEY
gh search code --owner klarlabs-studio -- '--certificate-identity'
gh search code --owner klarlabs-studio 'cosign verify'
gh search code --owner klarlabs-studio --extension pub
```

## 1. A post-quantum identity per signer box

On the box's Mac, as the box user. Use a **new** keychain account, so the box can still open today's file until the switch in step 5:

```sh
kiln signing identity --box <box>-pq        # prints: recipient: age1pq1…
```

- [ ] Recipient noted for each signer box. It's public.
- [ ] Optional and recommended: an offline recovery identity, also post-quantum (`age-keygen` from age 1.4 makes one by default), kept off every box. Note its `age1pq1…` recipient.

## 2. A new key, encrypted to post-quantum recipients only

In a development clone, on a branch. Never in `~/Developer/klarlabs/boxes/<box>`, which is the box's live checkout. Keep the old public key so already-signed artifacts can still be verified:

```sh
git switch -c chore/rotate-signing-key
mkdir -p .kiln/signing/retired
git mv .kiln/signing/cosign.pub ".kiln/signing/retired/cosign-$(date +%Y%m%d).pub"
kiln signing init --box <box>-pq --rotate \
  --recipient <other signer box's age1pq1…> \
  --recipient <recovery age1pq1…>
git add -A .kiln/signing
git commit -m "chore(signing): rotate the cosign key to post-quantum recipients (#272)"
```

The old fingerprint is the one the box pins today (`KILN_SIGNING_KEY_FINGERPRINT` in its unit, and in `kiln doctor`'s "is pinned (sha256:…)" line). `init` refuses any classic recipient, including a box whose identity is still classic. It prints the new public key's `sha256:…` fingerprint and no key material. The new `cosign.key.sops.json` replaces the old one in the tree; the old ciphertext stays only in history (step 7).

- [ ] New fingerprint noted: `sha256:…`
- [ ] `sops decrypt` is **not** needed and not run. The key is checked by `init`'s own self-check and, on the box, by `kiln doctor`.

## 3. Every verifier learns the new public key first

A verifier must accept the new key **before** anything is signed with it, and keep accepting the old one until step 7. That is ADR 0001's key list:

- [ ] **RollOps**: add the new public key next to the old one for this repository's watch, and in `rollopsd-cosign` if that is the verifier for these images. Until a watch can hold two keys (RollOps' R2 in the [signing-migration handoff](signing-migration.md#handoff-to-rollops)), it holds one: then the switch is one coordinated step (merge in step 4, swap the watch key, the box's next tick), and nothing tags in between.
- [ ] **kraftsport-coach**, if its releases use this key: its verify scripts and `.rollops/README.md` name the new key, and `deploy/cosign-release.pub` keeps the old one for already-released versions.
- [ ] **vorhut's manifest**: its `rollopsd-cosign` ConfigMap carries the same key as RollOps', so it changes in the same step. Otherwise the next `kubectl apply` of vorhut's manifest puts the old key back.
- The box pin changes at the switch (step 5), not here.

## 4. Merge the rotation PR

- [ ] The repository's CI passes, including the required `nox` check (the shared workflow at `klarlabs-studio/.github` 042a430 or later recognises SOPS ciphertext).
- [ ] Merged. The box's next tick fetches it.

**Do step 5 straight after step 4, and push no tag in between.** The merged file is encrypted only to the new post-quantum identity, so a box still on its old identity can't open it: a tag before the switch fails to sign.

## 5. Switch each signer box to its post-quantum identity

```sh
cd ~/Developer/klarlabs/boxes/<box>
env KILN_COSIGN_KEY=sops://.kiln/signing/cosign.key.sops.json \
  KILN_SIGNING_IDENTITY=keychain:<box>-pq \
  KILN_SIGNING_KEY_FINGERPRINT=sha256:<new> \
  kiln box install            # plus the box's other carried settings, and --user for a box with its own user
kiln doctor                   # the key at <watched branch> opens and is pinned; no X25519 warning
```

The pin can name the new key alone: from here on the box can open only the new file, so it can sign with nothing else. The old key's overlap lives with the verifiers (step 3), not on the box.

- [ ] `kiln doctor` shows no `encrypted to classic X25519 recipients` warning and confirms the new fingerprint.

## 6. First tag after the switch

- [ ] `kiln verify <image>@<digest> --key .kiln/signing/cosign.pub` passes for each image.
- [ ] RollOps admits the release with the new key.

## 7. Retire the old key

When no artifact signed with the old key is still deployed or due to be (the owner sets the window):

- [ ] RollOps drops the old public key from the watch and from `rollopsd-cosign`, and vorhut's manifest drops it from its copy of `rollopsd-cosign`.
- [ ] kraftsport-coach (if affected) drops the old key from its verify scripts.
- [ ] The old keychain identity is deleted on each box. This is owner-confirmed, because it deletes a credential:
      `/usr/bin/security delete-generic-password -s de.klarlabs.kiln.signing -a <box>`
- [ ] `.kiln/signing/retired/cosign-<date>.pub` stays in the tree as the record of what verified the old artifacts. It is public.
- [ ] **The old encrypted key is out of the tree** since step 2. Its ciphertext stays in history, and that is accepted: once the old public key is retired everywhere, decrypting it gains nothing that is admitted. History is **not** rewritten (no force-push). Delete any other copies the owner knows of (backups, forks, local branches).

## Re-encryption alone

`kiln signing reencrypt --box <box> [--recipient <age1pq1…>]…` keeps the committed key and encrypts it again, under a fresh data key, to post-quantum recipients only: the box's own, or the `--recipient` ones. Use it to move a key that was **only ever** post-quantum to a new identity or a new set of boxes. For a key that was ever classic, rotate (steps 1 to 7): re-encryption doesn't protect the old ciphertext in history.

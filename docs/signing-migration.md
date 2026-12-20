# Migrating boxes to per-repository signing keys

This is how each box moves off `k8s://signing/cosign-key` to its repository's
own SOPS-encrypted key ([ADR 0012](adr/0012-per-repository-signing-keys-under-sops-and-age.md)).
The cluster side is RollOps' job, because only RollOps touches production.
That part is written as a handoff at the end.

## Gate: nothing below runs yet

The owner set these conditions. Until they hold, no step that changes a box,
a tag, a release or a cask is taken:

- [ ] ADR 0012 finding **S3 (same uid)** is fixed or explicitly accepted by the
      owner.
- [ ] kiln with `sops://` support (#184, #185) is merged **and released**. A
      box runs the released cask, not a branch.
- [x] nox recognises SOPS ciphertext: **Nox-HQ/nox#1284** (closed
      2026-12-14) shipped in nox 1.71.0, and the shared CI workflow at
      `klarlabs-studio/.github` 042a430 runs it (kiln #187). Before it, nox
      reported the `ENC[AES256_GCM,…]` values and the age-armored data key of
      a SOPS file as high-entropy secrets (SEC-161, and SEC-629 on a
      post-quantum stanza). Code-scanning alerts are never dismissed (owner
      decision 2026-12-14). Measured on kiln #184's test fixtures: on the old
      pin `nox` failed on #185 and #186 with 12 alerts, and with #187's pin
      it raises none.
      **Per repository:** its CI must pin the shared workflow at 042a430 or
      later before its key PR opens, or that PR fails the required `nox`
      check.
- [ ] The owner confirms the rollout.

## Inventory (read from the units and pipelines on 2026-12-13)

| Box | Publishes | Signing today | Action |
|---|---|---|---|
| armada | nothing (`push: [prove]`; image commented out) | `k8s://` + `KUBECONFIG` | **A**: drop both, no key needed |
| dispatch | nothing | `k8s://` + `KUBECONFIG` | **A** |
| tokenops-team | nothing | `k8s://` + `KUBECONFIG` | **A** |
| skene | nothing | `k8s://` + `KUBECONFIG` | **A** |
| nox-intelligence | 1 image on tags (13 tag runs, last v0.25.0 succeeded) | `k8s://` + `KUBECONFIG` | **B**: the one box actually signing with the cluster key today |
| pet-medical | 5 images on tags (last v0.40.0 failed in `docker build`) | `k8s://` + `KUBECONFIG`, via `~/.local/bin/kiln-box` | **B**, see the pet-medical note |
| vorhut | 9 images on tags | `k8s://` + `KUBECONFIG` | **B** |
| kraftsport-coach | 3 images on tags | `k8s://` + `KUBECONFIG`; the repository also has its own workstation release key (`deploy/cosign-release.pub`, RollOps ADR-0013) | **B**, see the kraftsport-coach note |
| commerce-service | 1 image on semver tags; no tag run yet | **no key**: would sign keyless (a device flow nobody answers); `KUBECONFIG` set but unused | **C**: drop `KUBECONFIG`, add a key before the first tag |
| senat-os | 6 images on tags; no tag run yet | **no key**, as commerce-service; `KUBECONFIG` set but unused | **C** |

devatlas, episteme-api, netrun, nexa and rollops-studio already have
`KUBECONFIG=/dev/null` and no key. Nothing to do.

**A** removes the production credential from four boxes that never use it.
It is the cheapest risk reduction here and needs no key, no kiln release and
no RollOps change, but it is still a box change, so it waits for the gate.

## Procedure per box (B and C)

On the box's Mac, as the box user. Every command prints public values only.

1. **Identity**, once per box:

   ```sh
   kiln signing identity --box <box>
   ```

   This creates the keychain item `de.klarlabs.kiln.signing/<box>` and prints
   the recipient: a hybrid post-quantum one (`age1pq1…`), which sops 3.11 and
   later read. kiln makes no classic X25519 identity and encrypts to none
   (#272); a key that was ever classic is rotated as
   [signing-key-rotation](signing-key-rotation.md) describes.

2. **Key**, in a development clone on a branch (never in
   `~/Developer/klarlabs/boxes/<box>`, which is the box's live checkout):

   ```sh
   kiln signing init --box <box>
   git add .kiln/signing/cosign.key.sops.json .kiln/signing/cosign.pub
   git commit -m "chore(signing): per-repository cosign key (kiln ADR 0012)"
   ```

   Optional, and recommended: add `--recipient <offline recovery recipient>`,
   so losing the box doesn't lose the key.

   - [ ] PR opened in the repository; `cosign.pub` fingerprint (`sha256:…`)
         noted from the init output. The box pins it in step 5.

3. **RollOps lists the public key** for this repository's watch (handoff
   below). This happens before the box signs with it.

   - [ ] rollops PR merged and applied by RollOps.

4. **Merge** the repository PR.

5. **Switch the unit.** Set `KILN_COSIGN_KEY=sops://.kiln/signing/cosign.key.sops.json`,
   `KILN_SIGNING_IDENTITY=keychain:<box>` and
   `KILN_SIGNING_KEY_FINGERPRINT=<the sha256:… from step 2>`, and **drop the
   cluster credential**. kiln refuses to boot with a `sops://` key and no pin,
   and signs only with the pinned key.
   Since kiln ADR 0013 (#225), `kiln box install` pins the unit's
   `KUBECONFIG=/dev/null`, and a box reaches a cluster only through the
   kubeconfig named with `--kubeconfig` (`KILN_KUBECONFIG`). Reinstalling
   without `--kubeconfig` drops it; install says so when the unit it replaces
   had opted in:

   ```sh
   cd ~/Developer/klarlabs/boxes/<box>
   env KILN_COSIGN_KEY=sops://.kiln/signing/cosign.key.sops.json \
     KILN_SIGNING_IDENTITY=keychain:<box> \
     KILN_SIGNING_KEY_FINGERPRINT=sha256:<from step 2> \
     kiln box install           # no --kubeconfig; plus the box's other carried settings
   kiln doctor                  # repository key ok, no cluster credential warning
   ```

   For **A** boxes, the same reinstall without `KILN_COSIGN_KEY`,
   `KILN_SIGNING_IDENTITY` and `KILN_SIGNING_KEY_FINGERPRINT` is the whole
   change.

   - [ ] `kiln doctor`: "the key at refs/remotes/origin/main opens with the
         identity item and is pinned (sha256:…)", and no
         `KILN_KUBECONFIG`/`k8s://` warning, `SOPS_AGE_KEY` or sops
         `keys.txt` failure. doctor
         checks the watched branch as last fetched, not the box checkout's
         `HEAD`, which never moves (kiln ADR 0009), so run it after the
         box's next tick has fetched the merge.

6. **First tag after the switch.**

   - [ ] `kiln verify <image>@<digest> --key .kiln/signing/cosign.pub` passes
         for each image.
   - [ ] RollOps admits the release with the watch key.

### pet-medical

Its unit runs `~/.local/bin/kiln-box`, not the kiln binary. `kiln box install`
writes the kiln binary as the program, so after reinstalling, put the wrapper
back as the unit's program (or edit the plist's environment by hand instead
of reinstalling). The wrapper exports build secrets from
keychain items created with `-T /usr/bin/security`. Those items are readable
by any process of the user, the same class as S3. Keep the wrapper, but don't
put the age identity through it: `KILN_SIGNING_IDENTITY` is a reference that
kiln reads itself, and it must not appear in `KILN_KEYCHAIN_SECRETS`. Fix the
failing `docker build` from v0.40.0 first, so the first signed tag tests the
signing and nothing else.

### kraftsport-coach

The repository already signs releases on a workstation with
`deploy/cosign-release.pub`, and RollOps admits them with that key
(ADR-0013). The owner chooses one:

- **(recommended)** A new kiln key from `kiln signing init`. RollOps switches the watch's
  `admissionKeyFile` to it at cutover. Workstation releases then stop being
  admitted, so cut releases through the box from then on.
- Encrypt the existing release key with SOPS (the private key is on the
  workstation; the owner does this by hand with `sops encrypt --age <recipient>
  --input-type binary --output-type json cosign.key >
  .kiln/signing/cosign.key.sops.json`). Nothing changes for RollOps. **But**
  kiln hands cosign the key with `COSIGN_PASSWORD` empty (ADR 0012): the key
  must first be re-sealed with an empty cosign password, or the first tag
  fails to sign. cosign has no command for that which keeps the plaintext key
  off disk, which is one more reason for the recommended option.

### Rotation, identity rotation, revocation

ADR 0012 describes all three. Moving a key to a new identity:

```sh
kiln signing identity --box <box>-2027
kiln signing reencrypt --box <box> --recipient "$(kiln signing recipient --box <box>-2027)"
# PR, merge, set KILN_SIGNING_IDENTITY=keychain:<box>-2027, reinstall, then
/usr/bin/security delete-generic-password -s de.klarlabs.kiln.signing -a <box>
```

`--reencrypt` keeps the key whose public half is the committed `cosign.pub`
(and the pinned one, when `KILN_SIGNING_KEY_FINGERPRINT` is set in that
shell). It refuses any other key, so run it on a clean checkout of the main
branch. The pin does not change.

Rotating the cosign key itself (`kiln signing init --rotate`) needs RollOps to list the
new public key first, and the box's `KILN_SIGNING_KEY_FINGERPRINT` to list
both keys until the old one is retired. Until R2 below exists, a watch holds
one key, so the switch is a single coordinated step.

## Decommissioning the cluster key

After every B and C box has signed at least one admitted release with its
own key:

- [ ] RollOps: R5 below.
- [ ] Each host: delete `~/.kube/kiln-signer.config`. Owner-confirmed, since it
      deletes a credential file.
- [ ] `kiln doctor` on every box: no `KILN_KUBECONFIG`/`k8s://` warning, and
      under "cluster access" each box's runs reach no cluster.

## Handoff to RollOps

> For the `klarlabs-studio/rollops` repository. Only RollOps touches
> production, so every item below is RollOps' to implement and apply.
> Context: kiln ADR 0012.

kiln boxes are moving from the shared cluster-held signing key
(`k8s://signing/cosign-key`, read with a `kiln-signer` kubeconfig on each CI
box) to one cosign key per repository. The private keys are SOPS-encrypted in
each repository. The public key is `.kiln/signing/cosign.pub`. The cluster
should hold only public keys, and no build box any cluster credential.

| # | Need | Status in RollOps |
|---|---|---|
| R1 | Admit each repository's releases with **its own** public key, never a fleet-wide union: a key admits its own watch only | Exists: watch `admissionKeyFile` (ADR-0013, v1.2.2). Add a ConfigMap (for example `rollopsd-watch-keys`) holding each repository's `cosign.pub`, mount it, and set `admissionKeyFile` per watch as each box migrates |
| R2 | A **list** of keys per watch, any of which admits, for rotation overlap (kiln ADR 0001) | Missing. ADR-0013 rules it out of scope; without it a rotation is a single coordinated switch |
| R3 | The deploy-time **artifact gate** with the same per-watch scope | Missing. ADR-0013 notes the gate still checks every image with the fleet authority, so it must stay off (as production runs today) until this exists, or it refuses per-repository-signed images |
| R4 | Public keys only from RollOps' own reviewed configuration, never from the repository at the commit being deployed | Holds: a declaration cannot carry a key (ADR-0013 §1). Keep it that way: `cosign.pub` in the repository is input to a reviewed RollOps change, not something RollOps reads at deploy time |
| R5 | Remove the old path: delete Secret `signing/cosign-key`, the `kiln-signer` ServiceAccount, Role/RoleBinding and its token; retire the fleet `ROLLOPS_COSIGN_KEY` once no watch relies on it | After every box has migrated (see "Decommissioning") |
| R6 | Provenance and the source gate unchanged: `ROLLOPS_PROVENANCE_BUILDERS`, the commit join, warden's VSA. kiln signs provenance with the same repository key, so the watch key authenticates both | No change |

Order per repository: R1 for that watch (key listed), then the box switches,
then the first admitted release. R5 comes last, for the whole fleet.

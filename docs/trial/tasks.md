# Trial tasks

One task per participant. Read the task card out, or paste it. Nothing more.
The "observer" sections are for the owner, not the participant.

## Task 1: check an image somebody else built (target ≤ 5 min)

> Your team deploys `ghcr.io/actions/actions-runner` pinned to
> `sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300`.
> Before deploying it, you want to know that it was signed by the workflow
> `actions/runner/.github/workflows/docker-publish.yml` on `main`, and that its
> build provenance says the same. Use kiln to find out, and tell me what it
> told you.

Observer:
- Start: the README is open. Stop: they read out a verdict from `kiln verify`
  for that digest, run with a policy or flags that pin the identity and the
  builder.
- Not required: writing the policy from scratch. Copying the README's example
  counts.
- Worth noting: whether they understood the `unknown source gate` line, and
  whether they could say what it would take to make it `ok`.
- Stretch, if time remains and they use GitHub Actions: the same check against
  an image their own CI attested.

## Task 2: a private Go service (target ≤ 15 min)

> Here is a private Go service on GitHub (theirs, or a fresh repository with
> any small Go module and one test). Make kiln, running on your machine, gate
> its pull requests: open a pull request and get a green `Kiln / Prove` check
> on it.

Observer:
- Start: the README is open, the repository is cloned. Stop: a green
  `Kiln / Prove` on a pull request on GitHub.
- A box installed with `kiln box install` or a hand-run `kiln run`/`kiln watch`
  both count; note which they chose and why.
- Worth noting: how they got the token (`kiln login`), whether `kiln doctor`
  was run and read, and whether they understood what the gate ran.
- Afterwards: `kiln box uninstall` if they installed one.

## Task 3: a containerized app (target ≤ 30 min)

> Here is an app with a Dockerfile that needs a Postgres database for its
> tests (theirs, or the one `scripts/onboarding-measure.sh container`
> generates). Make kiln build it, sign the image and attach its provenance,
> pushed to a registry you can use. Then show me, from the registry, that the
> image is signed.

Observer:
- Start: the README is open, the repository is cloned, Docker is running.
  Stop: a signed image with provenance in their registry, shown with
  `kiln verify` or `cosign verify`.
- Their registry may be GHCR, Docker Hub or a local `registry:2`. Signing
  writes an entry to the public Sigstore transparency log unless they set up
  their own; tell them only if they ask, and count it as help.
- Worth noting: the signing key (generated? where kept?), `COSIGN_PASSWORD`,
  the database service, and whether the first gate run failed for missing
  dependencies.

## Closing questions (all tasks)

Ask in this order and write the answers down verbatim:

1. "Would you keep this running for your team? Why, or why not?"
2. "What was the most confusing moment?"
3. "What did you expect kiln to do that it did not?"
4. "On a scale from 1 to 5, how sure are you that the artifact is what you
   think it is? What would make you surer?"

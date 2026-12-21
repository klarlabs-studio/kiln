## Upload a task's SARIF to code scanning

Seven repos run github/codeql-action/upload-sarif so nox findings reach the Security tab. Give a task an `upload: {sarif: path}` declaration: kiln reads the file the task produced, gzips and base64s it, and posts it to the code-scanning API for the commit under test. Declarative rather than leaving it to `gh api` in the command, because the payload shape (commit_sha, ref, checkout_uri, base64 gzip) is fiddly enough that everyone gets it wrong once, and because a task that silently failed to upload looks identical to a clean scan. Fails the task if the upload is rejected. Note: code scanning on private repositories requires GitHub Advanced Security — verify the plan before relying on this for the private-repo migration.

---

## Migrate one private repository off Actions end to end

The proof, and the thing that will find what the feature list missed. Pick one private repo, express its whole gate in `.warden.yaml` (today kiln's own has vet/test/lint while Actions additionally runs the coverage gate, nox, build, examples, goreleaser check and govulncheck), point a kiln box at it with `kiln watch --every 1m`, require the Kiln checks in branch protection, and delete the workflow file. Write down what broke. Explicit non-goals: GitHub Pages deploys stay in Actions (a deployment belongs with RollOps), and npm publishing of public packages stays in Actions because npm provenance can only be minted from GitHub Actions or GitLab CI on cloud runners — though npm issues no provenance for private repositories at all, so private packages lose nothing by moving.

---

## Done

Shipped, and kept here so the list above stays future work only:

- **Fire scheduled tasks from the watch loop**: scheduled tasks fire from the watch tick, in [0.1.1](../CHANGELOG.md#011---2026-08-19).
- **Open a pull request from a task**: `pull_request:` on a task, in [0.1.1](../CHANGELOG.md#011---2026-08-19).
- **Retain a task's output files**: `keep:` on a task, in [0.1.1](../CHANGELOG.md#011---2026-08-19).
- **Service containers for the gate and tasks**: `services:` in `.kiln.yaml`, in [0.1.1](../CHANGELOG.md#011---2026-08-19).

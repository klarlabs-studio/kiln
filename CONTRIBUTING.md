# Contributing to kiln

Thanks for your interest in improving kiln. This project follows a
straightforward, test-first workflow.

## Getting started

```bash
git clone https://github.com/klarlabs-studio/kiln
cd kiln
go build ./...
make all        # fmt-check, vet, test, build
```

kiln requires **Go 1.26+**. It shells out to `git`, `warden`, `docker`,
`cosign`, `goreleaser` and optionally `nox` — `kiln doctor` reports which of
those a box is missing.

## The pipeline

| Step | Command | What it checks |
|---|---|---|
| format | `make fmt-check` | gofmt-clean |
| vet | `make vet` | `go vet` |
| lint | `make lint` | golangci-lint |
| tests | `make test` / `make race` | unit tests, with `-race` |
| coverage | `make cover` | per-package coverage |
| coverage floors | the `test` step of `warden run pre-push` | the `.coverctl.yaml` floors CI enforces, for the floored packages the push touches |
| examples | `make examples-check` | the shipped example configs still parse and plan |
| release config | `make dist-check` | `goreleaser check` |

`make release-check` runs the lot. CI runs the same gate.

The pre-push gate (`.warden.yaml`) runs vet, the tests, lint and nox. The
tests run once (#386), with `-race`, as `go run ./internal/tools/coverfloor
-all-tests`: it adds `-coverpkg` over the floored packages a push changes and
measures them from that same run, as CI does (over the tests of every
package that imports one; with a floor touched, no result comes from go's
test cache), so a push that lowers the floor of a package it
changes fails at the gate, not in CI (#316). Two cases still fail only in
CI: a change outside a floored package that lowers it (deleting the test
elsewhere that covers it), and a figure that differs on Linux because of
build-tagged files. With `-race` the profile counts hits atomically; a
statement still counts as covered when any test ran it, and no file in this
repository is built or skipped only under the race detector, so the floors
read the same with it on or off.

## What tests are for here

kiln is a supply-chain tool, and the pattern that has cost this project the
most time is **unit tests passing while the real integration was broken**:
a stubbed `warden` that exits 0 hides the fact that the real one would have
pushed; a mocked `cosign` hides an attestation nested one level too deep.

So:

- **A test must not depend on what happens to be on the developer's PATH.**
  Use the `stubTool` helper. A suite that passes only because you have cosign
  installed is a suite that fails in CI and, worse, passes for the wrong
  reason locally.
- **Prefer a test that fails against the old behaviour.** If a bug fix's test
  passes before the fix, it is testing something else.
- **Round-trip anything that leaves the process.** Attestation shapes, exit
  codes and CLI arguments are contracts with other programs.
- **Some tests run against a real warden,** opt-in: `KILN_TEST_WARDEN` names
  the binary, and `KILN_TEST_OLD_WARDEN` one from before merge-result proofs.
  CI runs them on Linux against the pinned, verified release
  (`scripts/real-warden-tests.sh`, #329) and fails if one skips. A new such
  test goes in `scripts/real-warden-tests.txt`; `internal/arch` refuses one
  that isn't there.

## Architecture

The tree is layered, inward only:

- `internal/domain/` — the centre: `config`, `isolation` (what an event is
  allowed to do, a pure function of event × fork: callers state intent, the
  policy decides), `run`, `policy`, `release`, `write` and the rest. It
  imports nothing internal.
- `internal/application/` — what kiln does, in the domain's terms and the
  ports it declares: `internal/application/{engine,watch,admission,poll,ports}`.
  `engine` is the one path a run takes; every surface calls it. Imports the
  domain only.
- `internal/infrastructure/` — the adapters that implement the ports: the
  phases (`internal/infrastructure/{prove,publish,verify}`), statements and
  who signed them (`internal/infrastructure/{attest,provenance}`), and
  `internal/infrastructure/execx`, the subprocess seam everything shells out
  through. Imports the domain and the application.
- `internal/interfaces/` — delivery: `internal/interfaces/{cli,mcpsrv,daemon}`.
  Outermost; it assembles, it does not decide.
- `internal/boot/` — the composition root, the one place that knows every
  layer.

`internal/arch` enforces the rule: a test fails the build when a layer
imports outward. Keep the phases ignorant of each other, and keep policy
decisions out of the surfaces.

## Commits & PRs

- **Conventional commits** — `feat:`, `fix:`, `docs:`, `chore:`, `refactor:`,
  `test:`.
- Keep commits atomic; each should pass the pipeline on its own.
- Open a PR against `main`; fill in the template. CI must be green.
- Prefer a proper fix over a workaround, and add a regression test for every
  bug.

## Boundaries

Some things are deliberately not features, and a PR adding them will be
declined however well it is written: an apply/canary/rollback path (that is
RollOps), an Actions runner protocol, a second check language beside
`.warden.yaml`, and a registry-touching prune. See
[Boundaries](README.md#boundaries) and
[`docs/competitive.md`](docs/competitive.md) for where kiln deliberately does
not compete.

## Reporting bugs / security

- Bugs and features: open an issue (templates provided).
- Security vulnerabilities: **do not** open a public issue — see
  [SECURITY.md](SECURITY.md).

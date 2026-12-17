# ADR 0013: A box reaches no cluster unless one is named

- Status: accepted (2026-12-17)
- Deciders: owner
- Issue: #181

## Context

A box ticks as the operator. Its launchd agent or systemd unit set no
`KUBECONFIG`, so every kube client a gate, a task or a pull request's script
started — `kubectl`, `helm`, `cosign` with a `k8s://` key, any client-go
program — read `~/.kube/config` and used its current context. On an operator's
machine that is often production. On the machine #181 was found on, 7 of 15
boxes fell back this way; the other 8 had `KUBECONFIG` added to the plist by
hand. A repository's release script called `kubectl cluster-info` whenever a
cluster answered.

Scrubbing `KUBECONFIG` from the environment, as fork runs already did, makes
this worse rather than better: unset is exactly what falls back.

## Decision

1. **Every subprocess kiln starts gets `KUBECONFIG` set explicitly.** In
   `execx.System.Run`, beside `HardenGit`: the value of `KILN_KUBECONFIG` when
   set, otherwise the null device, which loads as an empty configuration. An
   inherited `KUBECONFIG` is dropped, never trusted, because an operator
   shell that exported one for its own work is not an opt-in. `HELM_KUBE*`
   and `KUBERNETES_SERVICE_*` (helm's cluster flags, and the in-cluster
   service account a client falls back to with an empty kubeconfig) and
   Terraform's `KUBE_CONFIG_PATH`/`KUBE_CONFIG_PATHS` are dropped too.
   `HELM_KUBECONTEXT` is dropped even with an opt-in, so the opted-in file's
   own `current-context` must be the right one. The runner identity of a
   tree-scoped proof (ADR 0008) hashes the environment after this hardening.
2. **The opt-in is one named file.** `kiln box install --kubeconfig <file>`
   records it as `KILN_KUBECONFIG` (and `KUBECONFIG`) in the unit. It is not
   carried from the installing shell, it must be an existing regular file,
   and it is refused when it lies under `~/.kube` (by name or through a
   symlink), or is `~/.kube/config` under another name (a hard link, or a
   copy with the same contents). `KILN_KUBECONFIG` is a credential path, so a fork's scrubbed
   environment loses it and gets the null device.
3. **The unit pins it too.** Without the flag the unit carries
   `KUBECONFIG=/dev/null`, so anything the schedule runs outside kiln's seam,
   and an older kiln, cannot fall back either.
4. **Doctor reports it.** `kiln doctor` reads every installed box's unit and
   warns about one that sets no `KUBECONFIG`, an empty one, one naming a file
   under `~/.kube`, or one whose `KUBECONFIG` was added by hand without a
   matching `KILN_KUBECONFIG` (its runs now get `/dev/null`). It warns that
   `~/.kube/config` exists on the account when it does. With a `k8s://`
   signing key, it reads this repository's box unit, not the shell doctor
   runs in, and warns when the unit has no `KILN_KUBECONFIG`.
5. **Reinstalling says what it drops.** `kiln box install` without
   `--kubeconfig` over a unit that had an opt-in replaces it with
   `/dev/null`, and says so with the command that keeps it.

## Consequences

- A box that needs a cluster says which one, and with a file that can hold
  only what it needs. Production stays with RollOps (ADR 0002).
- Breaking for boxes that relied on an inherited or hand-added `KUBECONFIG`
  (a `k8s://` signer): they must be reinstalled with `--kubeconfig`. Doctor
  names them.
- An interactive `kiln` started from a shell gives cosign `/dev/null` too,
  unless that shell exports `KILN_KUBECONFIG`. An exported `KUBECONFIG` no
  longer counts.
- **What this does not stop: a hostile pull request.** The pin stops an
  *accidental* fallback, such as a release script that calls `kubectl` when
  a cluster answers. It does not stop a fork's gate that wants a cluster. A
  box runs as the operator, and on macOS there is no Landlock and an
  untrusted run keeps the real `HOME`. So a fork's gate can run `env -u
  KUBECONFIG kubectl …`, which falls back to `~/.kube/config`, or
  `kubectl --kubeconfig ~/.kube/config`. It can also mint fresh access with
  `aws eks update-kubeconfig`, `gcloud container clusters get-credentials`
  or `az aks get-credentials` from `~/.aws`, `~/.config/gcloud` or
  `~/.azure`. Only two things stop that: running boxes as a separate user
  whose home holds no production credentials, or keeping production
  credentials off the account that runs boxes. Under the org rule (only
  RollOps touches production) the second is the expectation for any machine
  that runs boxes. Doctor warns whenever `~/.kube/config` exists.

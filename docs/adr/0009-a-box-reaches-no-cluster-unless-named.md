# ADR 0009: A box reaches no cluster unless one is named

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
   service account a client falls back to with an empty kubeconfig) are
   dropped too.
2. **The opt-in is one named file.** `kiln box install --kubeconfig <file>`
   records it as `KILN_KUBECONFIG` (and `KUBECONFIG`) in the unit. It is not
   carried from the installing shell, it must be an existing regular file,
   and it is refused when it is `~/.kube/config` by name, symlink or hard
   link. `KILN_KUBECONFIG` is a credential path, so a fork's scrubbed
   environment loses it and gets the null device.
3. **The unit pins it too.** Without the flag the unit carries
   `KUBECONFIG=/dev/null`, so anything the schedule runs outside kiln's seam,
   and an older kiln, cannot fall back either.
4. **Doctor reports it.** `kiln doctor` reads every installed box's unit and
   warns about one that sets no `KUBECONFIG`, an empty one, or one naming
   `~/.kube/config`; and warns that `~/.kube/config` exists on the account
   when it does. A `k8s://` signing key without `KILN_KUBECONFIG` is a warning.

## Consequences

- A box that needs a cluster says which one, and with a file that can hold
  only what it needs. Production stays with RollOps (ADR 0002).
- Breaking for boxes that relied on an inherited or hand-added `KUBECONFIG`
  (a `k8s://` signer): they must be reinstalled with `--kubeconfig`. Doctor
  names them.
- Not covered: a step that names `~/.kube/config` itself (`kubectl
  --kubeconfig ~/.kube/config`) still reads it, because the box runs as the
  operator. The environment no longer leads there; keeping the file out of
  reach takes a separate user, or production credentials off the account.

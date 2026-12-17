package execx

import (
	"os"
	"strings"
)

// KubeconfigOptIn names the one kubeconfig a box's trusted runs may use: a
// least-privilege file for a k8s:// signer or a test cluster, recorded in
// the unit by `kiln box install --kubeconfig` (#181). It is the only way a
// child of kiln reaches a cluster. A fork's run loses it in Scrub.
const KubeconfigOptIn = "KILN_KUBECONFIG"

// kubeTargetPrefixes are variables that point a kube client at a cluster
// without a kubeconfig: helm's flags as environment (HELM_KUBECONTEXT,
// HELM_KUBEAPISERVER, HELM_KUBETOKEN, …), and the in-cluster service account
// client-go falls back to when the kubeconfig it was given is empty.
var kubeTargetPrefixes = []string{"HELM_KUBE", "KUBERNETES_SERVICE_"}

// kubeTargetNames are kubeconfig paths under other names: Terraform's
// kubernetes and helm providers read KUBE_CONFIG_PATH(S) instead of
// KUBECONFIG.
var kubeTargetNames = map[string]bool{
	"KUBECONFIG":        true,
	"KUBE_CONFIG_PATH":  true,
	"KUBE_CONFIG_PATHS": true,
}

// ChildEnv is the environment a subprocess actually gets from env: git
// hardened (#141) and kube pinned (#181). System.Run applies it; anything
// that describes what a child runs with (a runner identity, #191) must too.
func ChildEnv(env []string) []string { return HardenKube(HardenGit(env)) }

// HardenKube returns env with the kube client configuration every subprocess
// kiln starts gets, whatever kiln itself inherited (#181).
//
// An unset KUBECONFIG is not "no cluster": kubectl, helm and every client-go
// program then read ~/.kube/config and use its current context, which on an
// operator's machine is often production. A box ticks as the operator, and a
// pull request can add a kubectl call to a gate, so a child gets KUBECONFIG
// set explicitly: to the opted-in file, or to the null device, which loads as
// an empty configuration naming no cluster. An inherited KUBECONFIG is
// dropped rather than trusted, because an operator shell that exported one
// for their own work is not an opt-in for kiln's runs.
//
// HELM_KUBECONTEXT goes too, even with an opt-in: the opted-in file's own
// current-context is the one used.
//
// This stops an accidental fallback, not a hostile step. A child that runs
// `env -u KUBECONFIG kubectl …`, names ~/.kube/config, or mints a kubeconfig
// from the operator's cloud credentials still reaches a cluster: the box runs
// as the operator, and on macOS a fork's gate keeps the real HOME. Only a
// separate box user, or no production credentials on the account, stops
// that (ADR 0013).
func HardenKube(env []string) []string {
	optIn := ""
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if name == KubeconfigOptIn {
			optIn = value
		}
		if kubeTargetNames[name] || hasAnyPrefix(name, kubeTargetPrefixes) {
			continue
		}
		out = append(out, kv)
	}
	if optIn == "" {
		optIn = os.DevNull
	}
	return append(out, "KUBECONFIG="+optIn)
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

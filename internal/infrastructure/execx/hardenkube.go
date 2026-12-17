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
// This keeps the environment from leading a client to a cluster. It cannot
// stop a step that names ~/.kube/config itself; only running the box as a
// user without that file does.
func HardenKube(env []string) []string {
	optIn := ""
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if name == KubeconfigOptIn {
			optIn = value
		}
		if name == "KUBECONFIG" || hasAnyPrefix(name, kubeTargetPrefixes) {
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

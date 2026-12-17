package execx

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// envValue is the last value env gives name, as exec would see it.
func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value = v
		}
	}
	return value
}

// An unset KUBECONFIG is not "no cluster": kubectl, helm and every client-go
// program fall back to ~/.kube/config and its current context, which on an
// operator's machine is often production (#181). A child must be handed a
// kubeconfig that names no cluster, whatever kiln itself inherited.
func TestChildrenGetAKubeconfigThatNamesNoCluster(t *testing.T) {
	for name, env := range map[string][]string{
		"unset":           {"PATH=/bin"},
		"empty":           {"PATH=/bin", "KUBECONFIG="},
		"inherited":       {"PATH=/bin", "KUBECONFIG=/home/op/.kube/config"},
		"inherited list":  {"PATH=/bin", "KUBECONFIG=/home/op/kind.yaml:/home/op/.kube/config"},
		"empty opt-in":    {"PATH=/bin", "KUBECONFIG=/home/op/.kube/config", KubeconfigOptIn + "="},
		"duplicate entry": {"KUBECONFIG=/a", "PATH=/bin", "KUBECONFIG=/home/op/.kube/config"},
	} {
		t.Run(name, func(t *testing.T) {
			got := HardenKube(env)
			if v := envValue(got, "KUBECONFIG"); v != os.DevNull {
				t.Errorf("KUBECONFIG = %q, want %s: %v", v, os.DevNull, got)
			}
			if n := countVar(got, "KUBECONFIG"); n != 1 {
				t.Errorf("KUBECONFIG appears %d times: %v", n, got)
			}
			if v := envValue(got, "PATH"); v != "/bin" {
				t.Errorf("PATH lost: %v", got)
			}
		})
	}
}

// The other ways a kube client is pointed at a cluster without a kubeconfig:
// helm's own flags-as-environment, and the in-cluster service account a
// client falls back to when its kubeconfig is empty.
func TestChildrenLoseEveryOtherWayToNameACluster(t *testing.T) {
	got := HardenKube([]string{
		"HELM_KUBECONTEXT=prod", "HELM_KUBEAPISERVER=https://prod:6443",
		"HELM_KUBETOKEN=t", "HELM_KUBECAFILE=/ca.pem", "HELM_KUBEASUSER=admin",
		"KUBERNETES_SERVICE_HOST=10.0.0.1", "KUBERNETES_SERVICE_PORT=443",
		"KUBE_CONFIG_PATH=/home/op/.kube/config", "KUBE_CONFIG_PATHS=/home/op/.kube/config",
		"HELM_NAMESPACE=default", "PATH=/bin",
	})
	for _, kv := range got {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "HELM_KUBE") || strings.HasPrefix(name, "KUBERNETES_SERVICE_") ||
			strings.HasPrefix(name, "KUBE_CONFIG_PATH") {
			t.Errorf("%s reached a child", kv)
		}
	}
	// Not a cluster address: a namespace says where, never which cluster.
	if v := envValue(got, "HELM_NAMESPACE"); v != "default" {
		t.Errorf("HELM_NAMESPACE dropped: %v", got)
	}
}

// The documented opt-in: a box installed with --kubeconfig records the file
// in KILN_KUBECONFIG, and its trusted runs (a k8s:// signer) use that file and
// nothing else.
func TestAnOptedInKubeconfigIsTheOnlyOneAChildSees(t *testing.T) {
	got := HardenKube([]string{
		"KUBECONFIG=/home/op/.kube/config",
		KubeconfigOptIn + "=/etc/kiln/signer.kubeconfig",
	})
	if v := envValue(got, "KUBECONFIG"); v != "/etc/kiln/signer.kubeconfig" {
		t.Errorf("KUBECONFIG = %q, want the opted-in file", v)
	}
}

// A fork's run is scrubbed before it starts, so it loses the opt-in with every
// other credential path and is left with the empty kubeconfig.
func TestAForkNeverSeesTheOptedInKubeconfig(t *testing.T) {
	for _, name := range []string{KubeconfigOptIn, "KUBE_CONFIG_PATH", "KUBE_CONFIG_PATHS"} {
		if !IsSecretVar(name) {
			t.Fatalf("%s reaches a fork", name)
		}
	}
	got := HardenKube(Scrub([]string{KubeconfigOptIn + "=/etc/kiln/signer.kubeconfig", "PATH=/bin"}))
	if v := envValue(got, "KUBECONFIG"); v != os.DevNull {
		t.Errorf("fork KUBECONFIG = %q, want %s", v, os.DevNull)
	}
}

// End to end through the seam every subprocess takes, with a HOME that holds
// a kubeconfig naming a production context. Neither an inherited environment
// (Env nil) nor an explicit one may hand the child a way to it.
func TestEverySubprocessIsKeptOffTheOperatorsKubeconfig(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".kube"), 0o700); err != nil {
		t.Fatal(err)
	}
	prod := filepath.Join(home, ".kube", "config")
	if err := os.WriteFile(prod, []byte("current-context: production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("KUBECONFIG", prod)
	t.Setenv("HELM_KUBECONTEXT", "production")
	t.Setenv(KubeconfigOptIn, "")

	script := `printf '%s|%s' "${KUBECONFIG-unset}" "${HELM_KUBECONTEXT-unset}"`
	for name, env := range map[string][]string{
		"inherited": nil,
		"explicit":  append(os.Environ(), "KUBECONFIG="+prod),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := NewSystem().Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", script}, Env: env})
			if err != nil {
				t.Fatal(err)
			}
			if want := os.DevNull + "|unset"; res.Stdout != want {
				t.Errorf("child saw %q, want %q", res.Stdout, want)
			}
		})
	}
}

func countVar(env []string, name string) int {
	return len(slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return !strings.HasPrefix(kv, name+"=")
	}))
}

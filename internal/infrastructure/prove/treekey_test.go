package prove

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

const runnerID = "kiln-runner-v1:sha256:0123abcd"

var samePR = isolation.For(isolation.EventPullRequest, false)

func gateLine(t *testing.T, fake *execx.Fake) *execx.Cmd {
	t.Helper()
	cmd := fake.Find("warden run pre-push")
	if cmd == nil {
		t.Fatalf("gate not run: %s", fake.Transcript())
	}
	return cmd
}

func TestATrustedHeadRecordsATreeScopeWhenAsked(t *testing.T) {
	for name, policy := range map[string]isolation.Policy{"push": trusted, "same-repo pull request": samePR} {
		t.Run(name, func(t *testing.T) {
			fake := fakeRepo()
			_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: "/repo", SHA: "abc123", Policy: policy, TreeRunner: runnerID,
			})
			line := gateLine(t, fake).String()
			if !strings.Contains(line, "--attest-only --proof-key tree --runner "+runnerID) {
				t.Errorf("gate not asked for a tree scope bound to the runner: %s", line)
			}
		})
	}
}

func TestWithoutARunnerTheProofIsCommitKeyed(t *testing.T) {
	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})
	if line := gateLine(t, fake).String(); strings.Contains(line, "--proof-key") || strings.Contains(line, "--runner") {
		t.Errorf("default gate changed: %s", line)
	}
}

func TestAForkRunNeverRecordsATreeScope(t *testing.T) {
	// Even asked to: a fork's proof must never be reusable (warden ADR 0010 §6).
	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: untrusted, TreeRunner: runnerID,
	})
	if line := gateLine(t, fake).String(); strings.Contains(line, "--proof-key") || strings.Contains(line, runnerID) {
		t.Errorf("a fork's gate recorded a tree scope: %s", line)
	}
}

// TestAForkRunIsNeverSignedWithThePinnedKey holds kiln to warden ADR 0010
// §6: tree reuse rejects a fork's proof only because the fork's note is not
// signed by a key the verifier pins. warden signs with the key in its config
// directory, so a fork's gate gets a fresh, empty one: warden mints a
// throwaway key there, which nobody pins, and it is gone after the run.
func TestAForkRunIsNeverSignedWithThePinnedKey(t *testing.T) {
	pinned := t.TempDir()
	if err := os.WriteFile(filepath.Join(pinned, "signing.key"), []byte("pinned seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WARDEN_CONFIG_DIR", pinned)

	var keyDir string
	fake := fakeRepo()
	fake.On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		keyDir = lookup(c.Env, "WARDEN_CONFIG_DIR")
		entries, err := os.ReadDir(keyDir)
		if err != nil || len(entries) != 0 {
			t.Errorf("the fork's warden config dir %q is not fresh and empty: %v %v", keyDir, entries, err)
		}
		return execx.Result{}, nil
	}})
	w := NewWarden(fake, "warden", "nox")
	w.GoCache = "/var/kiln/go-build/box"
	_ = w.Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: untrusted, TreeRunner: runnerID,
	})

	cmd := gateLine(t, fake)
	if keyDir == "" || keyDir == pinned {
		t.Fatalf("a fork's gate signs with the pinned key's directory: WARDEN_CONFIG_DIR=%q", keyDir)
	}
	if n := strings.Count(strings.Join(cmd.Env, "\n"), "WARDEN_CONFIG_DIR="); n != 1 {
		t.Errorf("WARDEN_CONFIG_DIR set %d times; the inherited one must be replaced", n)
	}
	if _, err := os.Stat(keyDir); !os.IsNotExist(err) {
		t.Errorf("the throwaway key outlived the run: %v", err)
	}
	if cmd.Confine == nil || !slices.Contains(cmd.Confine.Writable, keyDir) {
		t.Errorf("a confined fork gate cannot write its throwaway key: %+v", cmd.Confine)
	}
}

func TestATrustedHeadSignsWithTheBoxKey(t *testing.T) {
	// The proofs reuse rests on: a push's, and a same-repo pull request's,
	// whose head anyone with push access wrote anyway.
	t.Setenv("WARDEN_CONFIG_DIR", "/pinned")
	for name, policy := range map[string]isolation.Policy{"push": trusted, "same-repo pull request": samePR} {
		t.Run(name, func(t *testing.T) {
			fake := fakeRepo()
			_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: "/repo", SHA: "abc123", Policy: policy,
			})
			cmd := gateLine(t, fake)
			if cmd.Env != nil && lookup(cmd.Env, "WARDEN_CONFIG_DIR") != "/pinned" {
				t.Errorf("a trusted head's gate does not sign with the box's key: %q", lookup(cmd.Env, "WARDEN_CONFIG_DIR"))
			}
		})
	}
}

func TestGateEnvironIsWhatTheGateRunsWith(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_secret")
	w := NewWarden(fakeRepo(), "warden", "nox")
	w.GoCache = "/var/kiln/go-build/box"

	push := w.GateEnviron(trusted)
	if lookup(push, "GITHUB_TOKEN") != "ghp_secret" || lookup(push, "GOCACHE") != "/var/kiln/go-build/box" {
		t.Errorf("a push's gate environment is not the inherited one with kiln's cache")
	}
	pr := w.GateEnviron(samePR)
	if lookup(pr, "GITHUB_TOKEN") != "" || lookup(pr, "KILN_ISOLATED") != "1" ||
		lookup(pr, "GOCACHE") != "/var/kiln/go-build/box-untrusted" {
		t.Errorf("a pull request's gate environment is not the isolated one")
	}
}

// The runner identity hashes what the gate's process receives, which is the
// gate environment after execx's hardening: an operator's KUBECONFIG is not
// part of it, the box's opt-in is, and a fork never has the opt-in (#181,
// review of #225).
func TestRunnerEnvironIsWhatTheGateProcessReceives(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KUBECONFIG", "/home/op/.kube/config")
	t.Setenv(execx.KubeconfigOptIn, "")
	w := NewWarden(fakeRepo(), "warden", "nox")

	if got := lookup(w.RunnerEnviron(trusted), "KUBECONFIG"); got != os.DevNull {
		t.Errorf("trusted runner KUBECONFIG = %q, want %s", got, os.DevNull)
	}
	if lookup(w.RunnerEnviron(trusted), "GIT_CONFIG_COUNT") == "" {
		t.Error("runner environment lacks kiln's git hardening")
	}

	t.Setenv(execx.KubeconfigOptIn, "/etc/kiln/signer.kubeconfig")
	if got := lookup(w.RunnerEnviron(trusted), "KUBECONFIG"); got != "/etc/kiln/signer.kubeconfig" {
		t.Errorf("trusted runner KUBECONFIG = %q, want the opt-in", got)
	}
	if got := lookup(w.RunnerEnviron(samePR), "KUBECONFIG"); got != os.DevNull {
		t.Errorf("pull request runner KUBECONFIG = %q, want %s", got, os.DevNull)
	}
}

func lookup(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if n, v, ok := strings.Cut(kv, "="); ok && n == name {
			value = v
		}
	}
	return value
}

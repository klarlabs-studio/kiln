package execx

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestSystemRunCapturesOutput(t *testing.T) {
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", "printf out; printf err >&2"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Stdout != "out" || res.Stderr != "err" {
		t.Errorf("Result = %+v", res)
	}
}

func TestSystemRunNonZeroIsAnExitError(t *testing.T) {
	_, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", "echo boom >&2; exit 3"},
	})

	code, ok := ExitCode(err)
	if !ok || code != 3 {
		t.Fatalf("ExitCode = (%d, %v), want (3, true)", code, ok)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error should quote stderr, got %v", err)
	}
}

func TestSystemRunMissingBinary(t *testing.T) {
	_, err := NewSystem().Run(t.Context(), Cmd{Name: "kiln-no-such-binary-xyz"})

	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("err = %v, want NotFoundError", err)
	}
	// A missing binary is not an exit code; conflating the two would let a
	// caller read "warden is not installed" as "warden said no".
	if _, ok := ExitCode(err); ok {
		t.Error("a missing binary must not report an exit code")
	}
}

func TestSystemRunHonoursDirAndEnv(t *testing.T) {
	dir := t.TempDir()
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", "pwd; printf %s \"$KILN_PROBE\""},
		Dir: dir, Env: []string{"KILN_PROBE=set", "PATH=" + pathEnv(t)},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(res.Stdout, "set") {
		t.Errorf("env not applied: %q", res.Stdout)
	}
}

func TestSystemRunRespectsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := NewSystem().Run(ctx, Cmd{Name: "sh", Args: []string{"-c", "sleep 5"}})
	if err == nil {
		t.Fatal("want an error from a cancelled context")
	}
	// Cancellation is not a verdict about the command's subject.
	if _, ok := ExitCode(err); ok {
		t.Errorf("cancellation reported as an exit code: %v", err)
	}
}

// The retired keys name a signer whose proofs are still lent, and up to
// which commit (#323 review): like the trusted keys, a fork head must not
// learn which signature to forge.
func TestTheTrustedAndRetiredKeysAreWithheldFromAnUntrustedRun(t *testing.T) {
	for _, name := range []string{"KILN_TRUSTED_KEYS", "KILN_RETIRED_KEYS"} {
		if !IsSecretVar(name) {
			t.Errorf("%s reaches an untrusted run's environment", name)
		}
	}
}

func TestScrubRemovesCredentials(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"HOME=/home/build",
		envPair("GITHUB_"+"TOKEN", "ghp"+"_xxx"),
		// Built from parts: a literal NAME=value pair reads as a committed
		// credential to a scanner (#156). What Scrub sees is the same.
		envPair("KILN_TRUSTED_KEYS", "AAAA"),
		envPair("KILN_RETIRED_KEYS", "SHA256:old@"+strings.Repeat("c3", 20)),
		envPair("KILN_SIGNING_IDENTITY", "keychain:armada"),
		envPair("MY_APP_"+"SECRET", "hunter"+"2"),
		envPair("REGISTRY_"+"PASSWORD", "hunter"+"2"),
		envPair("AWS_SECRET_"+"ACCESS_KEY", "xxx"),
		"SSH_AUTH_SOCK=/tmp/agent.1",
		"CI=true",
		"malformed-no-equals",
	}

	got := Scrub(in)

	for _, keep := range []string{"PATH=/usr/bin", "HOME=/home/build", "CI=true"} {
		if !slices.Contains(got, keep) {
			t.Errorf("Scrub dropped an ordinary variable: %s", keep)
		}
	}
	for _, kv := range got {
		name, _, _ := strings.Cut(kv, "=")
		if IsSecretVar(name) {
			t.Errorf("Scrub kept a credential: %s", kv)
		}
	}
	if slices.Contains(got, "malformed-no-equals") {
		t.Error("Scrub kept a malformed entry")
	}
}

func TestIsSecretVarIsCaseInsensitive(t *testing.T) {
	for _, name := range []string{"github_token", "Api_Key", "my_password", "DB_CREDENTIALS"} {
		if !IsSecretVar(name) {
			t.Errorf("IsSecretVar(%q) = false", name)
		}
	}
	for _, name := range []string{"PATH", "HOME", "GOFLAGS", "KILN_DB", "KILN_DRY"} {
		if IsSecretVar(name) {
			t.Errorf("IsSecretVar(%q) = true", name)
		}
	}
}

func TestExitErrorTailsLongOutput(t *testing.T) {
	var b strings.Builder
	for i := range 40 {
		b.WriteString("line ")
		b.WriteByte(byte('a' + i%26))
		b.WriteByte('\n')
	}
	err := &ExitError{Cmd: "docker build", Code: 1, Stderr: b.String()}

	msg := err.Error()
	if !strings.HasPrefix(msg, "docker build: exit 1") {
		t.Errorf("message = %q", msg)
	}
	if !strings.Contains(msg, "…") {
		t.Error("long output should be elided, not quoted whole")
	}
}

func TestFakeMatchesLongestPrefix(t *testing.T) {
	f := NewFake().
		On("docker", Response{Stdout: "generic"}).
		On("docker push", Response{Stdout: "pushed"})

	res, err := f.Run(t.Context(), Cmd{Name: "docker", Args: []string{"push", "img"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Output() != "pushed" {
		t.Errorf("Output = %q, want pushed (the more specific prefix)", res.Output())
	}

	res, _ = f.Run(t.Context(), Cmd{Name: "docker", Args: []string{"build", "."}})
	if res.Output() != "generic" {
		t.Errorf("Output = %q, want generic", res.Output())
	}
}

func TestFakeNonZeroLooksLikeARealFailure(t *testing.T) {
	f := NewFake().On("warden verify", Response{ExitCode: 1, Stderr: "no note"})

	_, err := f.Run(t.Context(), Cmd{Name: "warden", Args: []string{"verify"}})
	code, ok := ExitCode(err)
	if !ok || code != 1 {
		t.Fatalf("ExitCode = (%d, %v), want (1, true)", code, ok)
	}
}

func TestFakeRecordsCalls(t *testing.T) {
	f := NewFake()
	_, _ = f.Run(t.Context(), Cmd{Name: "git", Args: []string{"fetch", "origin"}})
	_, _ = f.Run(t.Context(), Cmd{Name: "git", Args: []string{"rev-parse", "HEAD"}})

	if !f.Ran("git fetch") || f.Count("git") != 2 {
		t.Errorf("call recording wrong: %s", f.Transcript())
	}
	if c := f.Find("git rev-parse"); c == nil || c.Name != "git" {
		t.Errorf("Find missed the call: %s", f.Transcript())
	}
}

func TestFakeAbsentBinary(t *testing.T) {
	f := NewFake().Absent("cosign")

	_, err := f.Run(t.Context(), Cmd{Name: "cosign", Args: []string{"sign"}})
	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("err = %v, want NotFoundError", err)
	}
}

func pathEnv(t *testing.T) string {
	t.Helper()
	return "/usr/bin:/bin:/usr/local/bin"
}

// pemArg is an encrypted cosign key as an operator might paste it. Its
// armour is assembled so the fixture is not a private key to a scanner
// (#156); Cmd.String sees the same string either way.
var pemArg = "-----BEGIN " + "ENCRYPTED SIGSTORE " + "PRIVATE KEY-----\n" +
	"eyJrZGYiOnsibmFtZSI6InNjcnlwdCJ9fQ==\n" +
	"-----END " + "ENCRYPTED SIGSTORE " + "PRIVATE KEY-----"

// envPair is NAME=value, for fixtures a scanner would otherwise read as a
// committed credential.
func envPair(name, value string) string { return name + "=" + value }

// Cmd.String is what reaches the retry warnings, the publish error, stderr and
// the error field of the run record in .kiln/state.json — a git-tracked file.
// A key that arrives here despite envconfig.ValidateCosignKey (a library
// caller passing Options.Env, say) must not be written to any of them (#56).
func TestKeyMaterialIsNotRenderedIntoACommandString(t *testing.T) {
	c := Cmd{Name: "cosign", Args: []string{"sign", "--key", pemArg, "ghcr.io/x/y@sha256:aaa"}}

	got := c.String()

	if strings.Contains(got, "eyJrZGYi") {
		t.Errorf("the command string carries key material:\n%s", got)
	}
	if !strings.Contains(got, "[REDACTED key material]") {
		t.Errorf("no redaction marker, so a reader cannot tell a key was there:\n%s", got)
	}
	// The rest of the command has to survive, or the log stops being useful
	// for the failure it was written to explain.
	for _, want := range []string{"cosign", "sign", "--key", "ghcr.io/x/y@sha256:aaa"} {
		if !strings.Contains(got, want) {
			t.Errorf("redaction removed %q from %s", want, got)
		}
	}
}

// References are not secret, and blanking them would remove the evidence that
// the RIGHT key was used — which is what an operator debugging a signing
// failure needs, and what several tests in this repository assert.
func TestKeyReferencesAreLeftReadable(t *testing.T) {
	for _, ref := range []string{
		"cosign.key",
		"/etc/kiln/cosign.key",
		"env://COSIGN_PRIVATE_KEY",
		"k8s://kiln-system/cosign",
		"awskms:///alias/kiln",
		"139e6eb9e2611c76", // a warden signer fingerprint
	} {
		c := Cmd{Name: "cosign", Args: []string{"sign", "--key", ref}}
		if !strings.Contains(c.String(), ref) {
			t.Errorf("reference %q was redacted; it is not secret and its absence hides which key ran", ref)
		}
	}
}

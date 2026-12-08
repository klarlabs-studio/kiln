package verify

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Rotating the artifact key means a window in which artifacts signed by the
// old key and by the new one are both legitimate. A verifier that takes one
// key fails half of them for the length of the window, and the usual response
// to a verifier that fails good artifacts is to turn it off.
func TestAnyListedKeyMaySignDuringARotation(t *testing.T) {
	fake := healthy(t, statement(t, nil))
	fake.On("cosign verify --key old.pub", execx.Response{ExitCode: 1, Stderr: "error: no matching signatures"})
	fake.On("cosign verify-attestation --key old.pub", execx.Response{ExitCode: 1, Stderr: "error: no matching attestations"})

	opts := Options{Reference: ref, CosignKeys: []string{"old.pub", "new.pub"}}
	report, err := New(fake).Verify(t.Context(), opts)
	if err != nil {
		t.Fatalf("Verify: %v\n%s", err, report)
	}
	for _, name := range []string{"signature", "provenance"} {
		got := link(report, name)
		if got.Status != Pass {
			t.Errorf("%s = %s (%s)", name, got.Status, got.Detail)
		}
	}
	// Which key held is the fact an operator retiring the old one needs.
	if got := link(report, "signature"); !strings.Contains(got.Detail, "new.pub") {
		t.Errorf("signature detail = %q, want the key that verified it", got.Detail)
	}
}

func TestNoListedKeyMeansAFailedSignature(t *testing.T) {
	fake := healthy(t, statement(t, nil))
	fake.On("cosign verify ", execx.Response{ExitCode: 1, Stderr: "error: no matching signatures"})

	opts := Options{Reference: ref, CosignKeys: []string{"old.pub", "new.pub"}}
	report, _ := New(fake).Verify(t.Context(), opts)
	got := link(report, "signature")
	if got.Status != Fail {
		t.Fatalf("signature = %s", got.Status)
	}
	if !strings.Contains(got.Detail, "old.pub") || !strings.Contains(got.Detail, "new.pub") {
		t.Errorf("detail = %q, want every key that was tried", got.Detail)
	}
}

// A box that signs into its own transparency log produces signatures the
// public trust root knows nothing about. The verifier needs the same root.
func TestATrustedRootReachesEveryCosignCall(t *testing.T) {
	fake := healthy(t, statement(t, nil))
	opts := keyed()
	opts.TrustedRoot = "/etc/kiln/trusted_root.json"

	if _, err := New(fake).Verify(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"cosign verify ", "cosign verify-attestation"} {
		cmd := fake.Find(sub)
		if cmd == nil || !strings.Contains(cmd.String(), "--trusted-root /etc/kiln/trusted_root.json") {
			t.Errorf("%s = %v, want the trusted root", sub, cmd)
		}
	}
}

// What the first onboarding run saw, verifying an image signed into a private
// log: "not enough verified log entries from transparency log: 0 < 1". True,
// and it names neither the cause nor the flag that fixes it.
func TestALogEntryThisMachineDoesNotTrustIsExplained(t *testing.T) {
	fake := healthy(t, statement(t, nil))
	fake.On("cosign verify ", execx.Response{ExitCode: 1,
		Stderr: "Error: not enough verified log entries from transparency log: 0 < 1"})

	report, _ := New(fake).Verify(t.Context(), keyed())
	got := link(report, "signature")
	if got.Status != Fail {
		t.Fatalf("signature = %s", got.Status)
	}
	if !strings.Contains(got.Detail, "--trusted-root") {
		t.Errorf("detail = %q, want it to name --trusted-root", got.Detail)
	}
}

package prove

import (
	"errors"
	"io"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

func proveSaying(t *testing.T, out string) error {
	t.Helper()
	return NewWarden(wardenSays(out), "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Output: io.Discard,
	})
}

// A gate rejection whose output shows nothing the load could cause — a lint
// finding, a dependency conflict — is marked so the engine can keep it the
// commit's under load (#304). vorhut #410 failed npm's ERESOLVE 61 times,
// each thrown away as inconclusive.
func TestARejectionWithNoTimeoutInItsOutputIsMarked(t *testing.T) {
	for name, out := range map[string]string{
		"a dependency conflict": "npm error code ERESOLVE\nnpm error ERESOLVE could not resolve\nwarden: step js-check failed\n",
		"a lint finding":        "main.go:100:14: Error return value of `fmt.Fprintf` is not checked (errcheck)\nwarden: step lint failed\n",
		"warden's own load note": "lint failed\n         why: This ran at 52.61 on 10 core(s) — roughly 5.3x oversubscribed. " +
			"A wall-clock failure here may be the machine rather than your change\nwarden: step lint failed\n",
	} {
		t.Run(name, func(t *testing.T) {
			err := proveSaying(t, out)
			if !errors.Is(err, ports.ErrNoTimeoutSeen) || !errors.Is(err, ports.ErrGateFailed) {
				t.Fatalf("err = %v, want a gate failure marked ErrNoTimeoutSeen", err)
			}
			if strings.Contains(err.Error(), ports.ErrNoTimeoutSeen.Error()) {
				t.Errorf("the mark must not change the message: %v", err)
			}
		})
	}
}

// Anything the load can cause keeps the rejection unmarked, so it stays
// inconclusive under load, however early in the output it appeared.
func TestARejectionShowingAWallClockSymptomIsNotMarked(t *testing.T) {
	for name, out := range map[string]string{
		"golangci-lint's timeout":   "level=error msg=\"Timeout exceeded: try increasing it by passing --timeout option\"\n",
		"go test's timeout":         "panic: test timed out after 10m0s\n" + strings.Repeat("goroutine 1 [chan receive]:\n", 1<<13),
		"a context deadline":        "failed to load packages: context deadline exceeded\n",
		"vitest's lost worker":      "Error: [vitest-pool-runner]: Timeout waiting for worker to respond\n",
		"a killed process":          "signal: killed\n",
		"memory":                    "fatal error: runtime: cannot allocate memory\n",
		"a service not up yet":      "dial tcp 127.0.0.1:5432: connect: connection refused\n",
		"split across writes":       "",
		"the last line, unfinished": "warden: step test failed\nsignal: killed",
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			if out == "" {
				err = NewWarden(wardenSaysInParts("ok\n--- FAIL: TestSync: timed", " out after 30s\nwarden: step test failed\n"), "warden", "nox").
					Prove(t.Context(), ports.ProveRequest{RepoDir: "/repo", SHA: "abc123", Policy: trusted, Output: io.Discard})
			} else {
				err = proveSaying(t, out)
			}
			if errors.Is(err, ports.ErrNoTimeoutSeen) || !errors.Is(err, ports.ErrGateFailed) {
				t.Fatalf("err = %v, want an unmarked gate failure", err)
			}
		})
	}
}

// A host failure keeps its own meaning (#298): it is not the commit's.
func TestAHostFailureIsNotMarked(t *testing.T) {
	err := proveSaying(t, "go: writing build cache: no space left on device\n")
	if errors.Is(err, ports.ErrNoTimeoutSeen) || !errors.Is(err, ports.ErrHostFailed) {
		t.Fatalf("err = %v, want ErrHostFailed and no mark", err)
	}
}

// A line longer than kiln keeps between writes is still read: a symptom at
// its start is not lost when the rest of it arrives.
func TestASymptomEarlyInAnOverlongLineIsSeen(t *testing.T) {
	err := NewWarden(wardenSaysInParts("context deadline exceeded ", strings.Repeat("x", symptomLineBytes+1), "\n"), "warden", "nox").
		Prove(t.Context(), ports.ProveRequest{RepoDir: "/repo", SHA: "abc123", Policy: trusted, Output: io.Discard})
	if errors.Is(err, ports.ErrNoTimeoutSeen) {
		t.Fatalf("err = %v, want it unmarked", err)
	}
}

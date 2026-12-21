package prove

import (
	"errors"
	"io"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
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
		// Node's network errors under load: an npm registry fetch that timed
		// out or lost its socket is the machine's, not the change's.
		"npm's ETIMEDOUT":       "npm error code ETIMEDOUT\nnpm error network request to https://registry.npmjs.org/x failed, reason: connect ETIMEDOUT 104.16.0.35:443\n",
		"npm's ECONNRESET":      "npm error code ECONNRESET\nnpm error network aborted\n",
		"node's ECONNREFUSED":   "Error: connect ECONNREFUSED 127.0.0.1:5432\n",
		"npm's ESOCKETTIMEDOUT": "npm error code ESOCKETTIMEDOUT\n",
		"a socket hang up":      "FetchError: request to https://registry.npmjs.org/x failed, reason: socket hang up\n",
		"node's EAI_AGAIN":      "Error: getaddrinfo EAI_AGAIN registry.npmjs.org\n",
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

// wardenSaysInterleaved writes each part to the stream it names, in order,
// as a gate's stdout and stderr interleave.
func wardenSaysInterleaved(parts ...[2]string) *execx.Fake {
	return fakeRepo().On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		for _, p := range parts {
			w := c.Stdout
			if p[0] == "stderr" {
				w = c.Stderr
			}
			if w != nil {
				_, _ = io.WriteString(w, p[1])
			}
		}
		return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: c.String(), Code: 1}
	}})
}

// A symptom split across writes on one stream is still seen when the other
// stream writes in between: stdout and stderr are read line by line apart.
func TestASymptomSplitOnOneStreamIsSeenWhenTheOtherWritesBetween(t *testing.T) {
	err := NewWarden(wardenSaysInterleaved(
		[2]string{"stdout", "--- FAIL: TestSync: timed"},
		[2]string{"stderr", "warden: step test is running\n"},
		[2]string{"stdout", " out after 30s\n"},
		[2]string{"stderr", "warden: step test failed\n"},
	), "warden", "nox").Prove(t.Context(), ports.ProveRequest{RepoDir: "/repo", SHA: "abc123", Policy: trusted, Output: io.Discard})
	if errors.Is(err, ports.ErrNoTimeoutSeen) || !errors.Is(err, ports.ErrGateFailed) {
		t.Fatalf("err = %v, want an unmarked gate failure", err)
	}
}

// Nox's findings are read like the gate's output: a finding is the commit's
// under load, a scan the network timed out is not.
func TestNoxFindingsAreMarkedUnlessTheScanShowsASymptom(t *testing.T) {
	for name, tc := range map[string]struct {
		stderr string
		marked bool
	}{
		"a finding":           {"1 critical finding: hard-coded secret in config.go\n", true},
		"an advisory timeout": {"fetching advisories: context deadline exceeded\n", false},
		"a registry reset":    {"osv: read tcp: ECONNRESET\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			fake := fakeRepo().On("nox scan", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
				_, _ = io.WriteString(c.Stderr, tc.stderr)
				return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: c.String(), Code: 1, Stderr: tc.stderr}
			}})
			err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: "/repo", SHA: "abc123", Policy: trusted, Nox: true, Output: io.Discard,
			})
			if !errors.Is(err, ports.ErrGateFailed) {
				t.Fatalf("err = %v, want ports.ErrGateFailed", err)
			}
			if got := errors.Is(err, ports.ErrNoTimeoutSeen); got != tc.marked {
				t.Fatalf("marked = %v, want %v: %v", got, tc.marked, err)
			}
		})
	}
}

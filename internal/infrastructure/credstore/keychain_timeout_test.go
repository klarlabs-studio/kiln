package credstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// productionDeadline is the keychain timeout as it ships, written out so that
// changing it shows up here as a decision, not a side effect.
const productionDeadline = 5 * time.Second

// handDeadline is a keychain deadline the test expires itself, so nothing it
// proves depends on how fast the machine is (#309: under load, the old
// wall-clock version took 15 s to see a 5 s deadline fire).
type handDeadline struct {
	asked  time.Duration
	ctx    context.Context
	expire context.CancelFunc
}

func (h *handDeadline) bound(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	h.asked = timeout
	h.ctx, h.expire = context.WithCancel(parent)
	return h.ctx, h.expire
}

// hangingRunner stands in for `security` waiting on a permission dialog: it
// says when it is reached and returns only when its context is done. A call
// that reaches it without the keychain deadline is refused at once, so a
// lookup that is no longer bounded fails the test instead of hanging it.
type hangingRunner struct {
	deadline *handDeadline
	reached  chan struct{}
}

func (h *hangingRunner) Run(ctx context.Context, _ execx.Cmd) (execx.Result, error) {
	if h.deadline.ctx == nil || ctx.Done() != h.deadline.ctx.Done() {
		return execx.Result{}, errors.New("security was run without the keychain deadline")
	}
	close(h.reached)
	<-ctx.Done()
	return execx.Result{}, ctx.Err()
}

func (*hangingRunner) LookPath(string) (string, error) { return "/usr/bin/security", nil }

// hungKeychainGet runs keychainGet against a keychain that never answers,
// ends the deadline once the stand-in is waiting, and returns what the read
// reported and the timeout it asked for.
func hungKeychainGet(t *testing.T) (time.Duration, error) {
	t.Helper()
	d := &handDeadline{}
	r := &hangingRunner{deadline: d, reached: make(chan struct{})}
	s := &Store{Runner: r, deadline: d.bound}

	done := make(chan error, 1)
	go func() {
		_, err := s.keychainGet(context.Background())
		done <- err
	}()
	select {
	case <-r.reached:
	case err := <-done:
		t.Fatalf("the read returned before it reached security, unbounded: %v", err)
	}
	d.expire()
	return d.asked, <-done
}

// A box tick blocked forever on `security find-generic-password`, having
// produced no output, because a keychain prompt never returns. An unattended
// process must not be able to block without limit on a credential lookup —
// whatever the reason: a locked keychain, an ACL invalidated by an OS update,
// a binary replaced by an upgrade.
func TestKeychainGet_DoesNotHangForever(t *testing.T) {
	asked, err := hungKeychainGet(t)

	if err == nil {
		t.Fatal("a hanging keychain reported success")
	}
	if !errors.Is(err, ErrKeychainBlocked) {
		t.Errorf("err = %v, want ErrKeychainBlocked", err)
	}
	if asked != productionDeadline {
		t.Errorf("deadline = %s, want the production %s", asked, productionDeadline)
	}
}

// The message has to point at the actual remedy. "no stored token" would send
// someone to `kiln login`, which is not the problem when a token is there and
// something is standing in front of it.
func TestKeychainGet_SaysWhatToDo(t *testing.T) {
	_, err := hungKeychainGet(t)
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"permission dialog", "GITHUB_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message does not mention %q: %v", want, err)
		}
	}
}

// deadlineSeen records the deadline security was run under, and answers.
type deadlineSeen struct {
	at time.Time
	ok bool
}

func (d *deadlineSeen) Run(ctx context.Context, _ execx.Cmd) (execx.Result, error) {
	d.at, d.ok = ctx.Deadline()
	return execx.Result{Stdout: "token\n"}, nil
}

func (*deadlineSeen) LookPath(string) (string, error) { return "/usr/bin/security", nil }

// Without a deadline set, a Store bounds the read by the real clock at
// keychainReadTimeout. Checked from the deadline itself, not by waiting for it.
func TestKeychainGet_IsBoundedByTheRealClockByDefault(t *testing.T) {
	seen := &deadlineSeen{}
	s := &Store{Runner: seen}

	start := time.Now()
	if _, err := s.keychainGet(context.Background()); err != nil {
		t.Fatal(err)
	}
	end := time.Now()

	if !seen.ok {
		t.Fatal("security ran with no deadline: a dialog nobody can see would hold the box forever")
	}
	if seen.at.Before(start.Add(productionDeadline)) || seen.at.After(end.Add(productionDeadline)) {
		t.Errorf("deadline %s is not %s after the call (call ran %s..%s)",
			seen.at.Format(time.RFC3339Nano), productionDeadline, start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
	}
}

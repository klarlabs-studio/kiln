package signingkey

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// productionDeadline is the keychain timeout as it ships, written out so that
// changing it shows up here as a decision, not a side effect.
const productionDeadline = 5 * time.Second

// handDeadline is a keychain deadline the test expires itself, so nothing it
// proves depends on how fast the machine is (#296, #309).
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

// hungSecurity stands in for `security` waiting on a dialog nobody can see:
// it says when it is reached and answers only when its context is done. A
// call that reaches it without the keychain deadline is refused at once, so
// a lookup that is no longer bounded fails the test instead of hanging it.
type hungSecurity struct {
	deadline *handDeadline
	reached  chan struct{}
}

func (h *hungSecurity) Run(ctx context.Context, _ execx.Cmd) (execx.Result, error) {
	if h.deadline.ctx == nil || ctx.Done() != h.deadline.ctx.Done() {
		return execx.Result{}, errors.New("security was run without the keychain deadline")
	}
	close(h.reached)
	<-ctx.Done()
	return execx.Result{}, ctx.Err()
}

func (*hungSecurity) LookPath(string) (string, error) { return SecurityPath, nil }

// A read that never answers is cut off at the production deadline and named
// as blocked, whatever the machine's load: the test ends the deadline once
// the stand-in is waiting, instead of waiting five seconds and timing it.
func TestAHungKeychainReadIsCutOffAtTheDeadline(t *testing.T) {
	for _, call := range []struct {
		name string
		do   func(*Keychain) error
	}{
		{"identity", func(k *Keychain) error { _, err := k.Identity(context.Background()); return err }},
		{"present", func(k *Keychain) error { return k.Present(context.Background()) }},
	} {
		t.Run(call.name, func(t *testing.T) {
			d := &handDeadline{}
			sec := &hungSecurity{deadline: d, reached: make(chan struct{})}
			k := &Keychain{Runner: sec, Account: "armada", Deadline: d.bound}

			done := make(chan error, 1)
			go func() { done <- call.do(k) }()
			select {
			case <-sec.reached:
			case err := <-done:
				t.Fatalf("the read returned before it reached security, unbounded: %v", err)
			}
			if d.asked != productionDeadline {
				t.Errorf("deadline = %s, want the production %s", d.asked, productionDeadline)
			}
			d.expire()
			if err := <-done; !errors.Is(err, ErrIdentityBlocked) {
				t.Fatalf("err = %v, want ErrIdentityBlocked", err)
			}
		})
	}
}

// deadlineSeen records the deadline security was run under, and answers.
type deadlineSeen struct {
	at time.Time
	ok bool
}

func (d *deadlineSeen) Run(ctx context.Context, _ execx.Cmd) (execx.Result, error) {
	d.at, d.ok = ctx.Deadline()
	return execx.Result{ExitCode: securityItemNotFound}, &execx.ExitError{Cmd: SecurityPath, Code: securityItemNotFound}
}

func (*deadlineSeen) LookPath(string) (string, error) { return SecurityPath, nil }

// Without a Deadline, a Keychain bounds each call by the real clock at
// keychainTimeout. Checked from the deadline itself, not by waiting for it.
func TestAKeychainCallIsBoundedByTheRealClockByDefault(t *testing.T) {
	seen := &deadlineSeen{}
	k := &Keychain{Runner: seen, Account: "armada"}

	start := time.Now()
	_ = k.Present(context.Background())
	end := time.Now()

	if !seen.ok {
		t.Fatal("security ran with no deadline: a dialog nobody can see would hold the box forever")
	}
	if seen.at.Before(start.Add(productionDeadline)) || seen.at.After(end.Add(productionDeadline)) {
		t.Errorf("deadline %s is not %s after the call (call ran %s..%s)",
			seen.at.Format(time.RFC3339Nano), productionDeadline, start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
	}
}

package admission

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// #399: a build that waits long says, every Remind, that it still waits and
// how long it has, so a release waiting up to two hours is never silent.
func TestALongWaitSaysAgainEveryRemind(t *testing.T) {
	m := newMachine(6)
	var logs syncBuffer
	g := m.gate(obs.NewTo(&logs, "info"))
	g.LoadWait = 60 * time.Millisecond
	g.Remind = 10 * time.Millisecond

	if _, err := g.Admit(t.Context(), entry("box-a")); !errors.Is(err, ports.ErrMachineLoaded) {
		t.Fatalf("err = %v, want ErrMachineLoaded", err)
	}
	said := strings.Count(logs.String(), "waiting for the machine load to drop")
	if said < 3 {
		t.Errorf("said %d times in a 60ms wait with a 10ms reminder, want at least 3:\n%s", said, logs.String())
	}
	if !strings.Contains(logs.String(), `"waited":"`) {
		t.Errorf("a reminder does not say how long the build has waited:\n%s", logs.String())
	}
}

// Without Remind, each reason is said once, as before.
func TestWithoutRemindAReasonIsSaidOnce(t *testing.T) {
	m := newMachine(6)
	var logs syncBuffer
	g := m.gate(obs.NewTo(&logs, "info"))
	g.LoadWait = 40 * time.Millisecond

	_, _ = g.Admit(t.Context(), entry("box-a"))
	if said := strings.Count(logs.String(), "waiting for the machine load to drop"); said != 1 {
		t.Errorf("said %d times, want once:\n%s", said, logs.String())
	}
}

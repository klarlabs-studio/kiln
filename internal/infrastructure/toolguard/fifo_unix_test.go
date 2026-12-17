//go:build unix

package toolguard

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO put where the binary was cannot hang the guard: neither the
// record nor the check opens it in a way that blocks.
func TestAFIFOInPlaceOfTheBinaryDoesNotHang(t *testing.T) {
	c := newClaudeBox(t)
	fifo := filepath.Join(c.versions, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("no FIFOs here: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchAndFinish(t, c.g, func() { relink(t, fifo, c.link) })
		if err := c.g.Verify(t.Context()); err == nil {
			t.Error("Verify passed with a FIFO in place of claude")
		}
		if _, ok := embeddedSigner(t.Context(), fifo); ok {
			t.Error("a FIFO has a signer")
		}
		if _, err := inspectPath(t.Context(), fifo); err == nil {
			t.Error("a FIFO inspects")
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the guard hung on a FIFO")
	}
}

package signingkey

import (
	"errors"
	"io"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// The identity goes to `security -i` on stdin. As an argument (`-w VALUE`)
// it would be in the process table for every process of the user to read.
func TestStoreSendsTheIdentityOnStdinNeverInArgv(t *testing.T) {
	var stdin string
	stored := false
	f := execx.NewFake()
	f.On(SecurityPath+" find-generic-password", execx.Response{Fn: func(execx.Cmd) (execx.Result, error) {
		if stored {
			return execx.Result{}, nil
		}
		return execx.Result{}, &execx.ExitError{Code: 44}
	}})
	f.On(SecurityPath+" -i", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		b, _ := io.ReadAll(c.Stdin)
		stdin, stored = string(b), true
		return execx.Result{}, nil
	}})

	k := &Keychain{Runner: f, Account: "armada"}
	if err := k.Store(t.Context(), []byte("AGE-SECRET-KEY-1TESTVALUE"), false); err != nil {
		t.Fatalf("Store: %v", err)
	}
	for _, c := range f.Calls() {
		if strings.Contains(strings.Join(c.Args, " "), "TESTVALUE") {
			t.Fatalf("the identity is in argv: %v", c.Args)
		}
	}
	for _, want := range []string{"add-generic-password", "-s " + KeychainService, "-a armada", "-T /usr/bin/security", "-w AGE-SECRET-KEY-1TESTVALUE"} {
		if !strings.Contains(stdin, want) {
			t.Errorf("security -i got %q, want it to contain %q", stdin, want)
		}
	}
	if strings.Contains(stdin, " -U ") {
		t.Error("a new identity must not silently replace one")
	}
}

func TestStoreNeverReplacesUnlessAsked(t *testing.T) {
	f := execx.NewFake() // the item exists
	k := &Keychain{Runner: f, Account: "armada"}
	if err := k.Store(t.Context(), []byte("AGE-SECRET-KEY-1X"), false); !errors.Is(err, ErrIdentityExists) {
		t.Fatalf("err = %v, want ErrIdentityExists", err)
	}
	if f.Ran(SecurityPath + " -i") {
		t.Fatal("wrote over an existing identity")
	}
	if err := k.Store(t.Context(), []byte("AGE-SECRET-KEY-1X"), true); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if c := f.Find(SecurityPath + " -i"); c == nil {
		t.Fatal("replace did not write")
	}
}

func TestStoreThatDidNotTakeIsAnError(t *testing.T) {
	f := execx.NewFake().On(SecurityPath+" find-generic-password", execx.Response{ExitCode: 44})
	err := (&Keychain{Runner: f, Account: "armada"}).Store(t.Context(), []byte("AGE-SECRET-KEY-1X"), false)
	if err == nil || strings.Contains(err.Error(), "AGE-SECRET") {
		t.Fatalf("err = %v", err)
	}
}

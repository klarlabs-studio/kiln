package policyfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadReadsTheShippedExamplePolicy(t *testing.T) {
	p, err := Load(filepath.Join("..", "..", "..", "examples", "policy.example.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(p.Checks()) == 0 {
		t.Error("the example policy requires nothing")
	}
}

func TestLoadNamesAMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "absent.yaml"))
	if err == nil || !strings.Contains(err.Error(), "absent.yaml") {
		t.Errorf("err = %v, want one naming the file", err)
	}
}

// A policy that does not parse is refused with its path, never read as an
// empty policy that requires nothing.
func TestLoadRefusesAnInvalidPolicyAndNamesIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("kind: NotAPolicy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("err = %v, want a refusal naming %s", err, path)
	}
}

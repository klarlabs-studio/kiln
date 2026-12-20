package signingkey

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// sopsFixture reads a file sops itself wrote, in sopsage's test data.
func sopsFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "sopsage", "testdata", name)) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// warnings records what a Source warns.
type warnings []string

func (w *warnings) warn(format string, args ...any) { *w = append(*w, fmt.Sprintf(format, args...)) }

// A file encrypted to a classic X25519 recipient still opens (#272): boxes
// keep publishing while it is moved. But it can be harvested now and opened
// once X25519 falls, so every open says so, naming the recipients and what
// to do.
func TestOpeningAClassicFileWarns(t *testing.T) {
	ids, err := age.ParseIdentities(bytes.NewReader(sopsFixture(t, "test-only-identity-x25519.txt")))
	if err != nil {
		t.Fatal(err)
	}
	repo := gittest.New(t)
	head := repo.Commit("key", keyPath, string(sopsFixture(t, "sops-x25519.json")))
	var w warnings
	s := &Source{Runner: execx.NewSystem(), Path: keyPath, Identity: &memIdentity{ids: ids}, Fingerprints: []string{testFP}, Warn: w.warn}

	// The fixture's plaintext is a placeholder, not a key: Open refuses it,
	// after it decrypted the file and warned.
	if _, err := s.Open(t.Context(), repo.Dir, head); !errors.Is(err, ErrNotAKey) {
		t.Fatalf("Open = %v, want ErrNotAKey", err)
	}
	if len(w) != 1 || !strings.Contains(w[0], "X25519") || !strings.Contains(w[0], "age1") ||
		!strings.Contains(w[0], "kiln signing reencrypt") {
		t.Errorf("warnings = %q, want one naming the classic recipient and the re-encryption", w)
	}
}

// A post-quantum file opens without a word.
func TestOpeningAPostQuantumFileDoesNotWarn(t *testing.T) {
	ids, recipient := newIdentity(t)
	repo := gittest.New(t)
	head := repo.Commit("key", keyPath, encrypted(t, testPEM, recipient))
	var w warnings
	s := &Source{Runner: execx.NewSystem(), Path: keyPath, Identity: ids, Fingerprints: []string{testFP}, Warn: w.warn}
	key, err := s.Open(t.Context(), repo.Dir, head)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	key.Close()
	if len(w) != 0 {
		t.Errorf("warned about a post-quantum file: %q", w)
	}
}

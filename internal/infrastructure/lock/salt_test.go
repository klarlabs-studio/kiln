//go:build unix

package lock

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// plantSalt writes the per-machine salt root's install script makes, owned
// by this process standing in for root.
func plantSalt(t *testing.T, slots, salt string, mode os.FileMode) {
	t.Helper()
	trustAsRoot(t)
	path := filepath.Join(slots, saltFile)
	if err := os.WriteFile(path, []byte(salt), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// trustAsRoot makes this process's uid the one the lock package takes for
// root's: a test cannot chown to root.
func trustAsRoot(t *testing.T) {
	t.Helper()
	was := saltOwner
	saltOwner = os.Getuid()
	t.Cleanup(func() { saltOwner = was })
}

// onlyPlace is the name of the one place in q's line.
func onlyPlace(t *testing.T, q *Queue) string {
	t.Helper()
	places, _ := filepath.Glob(filepath.Join(q.dir, placePrefix+"*"))
	if len(places) != 1 {
		t.Fatalf("places = %v, want one", places)
	}
	return filepath.Base(places[0])
}

// A place's name in a shared line is salted with a per-machine secret only
// root and the _kiln group read: from the name alone nobody confirms a
// repository they guess (#288).
func TestPlaceNamesInASharedLineAreSalted(t *testing.T) {
	names := map[string]string{}
	for _, salt := range []string{"0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"} {
		slots := shared(t)
		if err := os.Remove(filepath.Join(slots, saltFile)); err != nil {
			t.Fatal(err)
		}
		plantSalt(t, slots, salt, 0o640)
		q := NewQueue(QueueDirFor(slots))
		if _, err := q.Reserve(t.Context(), pull("secret-repo", 42, "bbbb")); err != nil {
			t.Fatal(err)
		}
		names[salt] = onlyPlace(t, q)
	}
	var got []string
	for _, n := range names {
		got = append(got, n)
		if strings.Contains(n, hash12("org/secret-repo")) {
			t.Errorf("place %s holds the unsalted hash of the repository", n)
		}
	}
	if got[0] == got[1] {
		t.Errorf("two salts give one place name %s", got[0])
	}
}

// A shared line whose salt is not root's, can be read by anyone, is a link
// or is missing is refused: a box that planted it would know it (#288).
func TestASharedLineRefusesASaltItCannotTrust(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, slots string)
	}{
		{"missing", func(*testing.T, string) {}},
		{"world-readable", func(t *testing.T, slots string) {
			plantSalt(t, slots, "0123456789abcdef0123456789abcdef", 0o644)
		}},
		{"a box's", func(t *testing.T, slots string) {
			if err := os.WriteFile(filepath.Join(slots, saltFile), []byte("0123456789abcdef0123456789abcdef"), 0o640); err != nil {
				t.Fatal(err)
			}
			was := saltOwner
			saltOwner = os.Getuid() + 1
			t.Cleanup(func() { saltOwner = was })
		}},
		{"a link", func(t *testing.T, slots string) {
			trustAsRoot(t)
			target := filepath.Join(t.TempDir(), "salt")
			if err := os.WriteFile(target, []byte("0123456789abcdef0123456789abcdef"), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(slots, saltFile)); err != nil {
				t.Fatal(err)
			}
		}},
		{"short", func(t *testing.T, slots string) { plantSalt(t, slots, "short", 0o640) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slots := shared(t)
			if err := os.Remove(filepath.Join(slots, saltFile)); err != nil {
				t.Fatal(err)
			}
			tc.plant(t, slots)
			q := NewQueue(QueueDirFor(slots))
			_, err := q.Reserve(t.Context(), pull("a", 1, "aaaa"))
			if err == nil || !strings.Contains(err.Error(), "salt") {
				t.Errorf("Reserve = %v, want a refusal naming the salt", err)
			}
		})
	}
}

// A box's own line, not shared, needs no salt.
func TestAPrivateLineNeedsNoSalt(t *testing.T) {
	q := NewQueue(QueueDirFor(t.TempDir()))
	if _, err := q.Reserve(t.Context(), pull("a", 1, "aaaa")); err != nil {
		t.Errorf("Reserve in a private line: %v", err)
	}
}

// A salt with a second link is refused, even root's: it may be a file of
// root's a box hard-linked there, not the salt (review of #290).
func TestASharedLineRefusesAHardLinkedSalt(t *testing.T) {
	slots := shared(t)
	if err := os.Link(filepath.Join(slots, saltFile), filepath.Join(t.TempDir(), "other")); err != nil {
		t.Skipf("cannot hard-link here: %v", err)
	}
	q := NewQueue(QueueDirFor(slots))
	if _, err := q.Reserve(t.Context(), pull("a", 1, "aaaa")); err == nil || !strings.Contains(err.Error(), "salt") {
		t.Errorf("Reserve = %v, want a hard-linked salt refused", err)
	}
}

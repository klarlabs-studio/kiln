package credstore_test

import (
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/credstore"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// noPATH is a runner that fails the test whenever credstore looks a tool up
// on PATH. On a box, PATH puts directories the box user (and so an
// untrusted run) can write ahead of /usr/bin: a `security` or `secret-tool`
// planted there would be handed the token on the next `kiln login` or
// trusted read (#230, the class of #167).
type noPATH struct {
	*execx.Fake
	t *testing.T
}

func (r noPATH) LookPath(name string) (string, error) {
	r.t.Errorf("credstore looked %q up on PATH", name)
	return r.Fake.LookPath(name)
}

// Every keychain command, on both platforms and through every operation,
// runs the tool by its fixed absolute path.
func TestCredstoreRunsItsKeychainToolsByFixedPath(t *testing.T) {
	for goos, want := range map[string]string{
		"darwin": credstore.SecurityPath,
		"linux":  credstore.SecretToolPath,
	} {
		t.Run(goos, func(t *testing.T) {
			f := execx.NewFake()
			s := &credstore.Store{
				Runner: noPATH{f, t}, Dir: t.TempDir(), GOOS: goos,
				Installed: func(string) bool { return true },
			}
			s.Describe()
			if _, err := s.Set(t.Context(), "ghp_example"); err != nil {
				t.Fatal(err)
			}
			_, _, _ = s.Get(t.Context())
			if err := s.Delete(t.Context()); err != nil {
				t.Fatal(err)
			}
			calls := f.Calls()
			if len(calls) < 3 {
				t.Fatalf("calls = %v, want a write, a read and a delete", f.Lines())
			}
			for _, c := range calls {
				if c.Name != want {
					t.Errorf("ran %q, want only %s", c.Name, want)
				}
			}
		})
	}
}

// The pinned paths are the system's own, never a name a PATH lookup would
// resolve.
func TestThePinnedToolsAreAbsoluteSystemPaths(t *testing.T) {
	for _, p := range []string{credstore.SecurityPath, credstore.SecretToolPath} {
		if p != "/usr/bin/security" && p != "/usr/bin/secret-tool" {
			t.Errorf("pinned tool %q is not the system's own", p)
		}
	}
}

// Describe asks whether the fixed path exists, not whether PATH has a tool
// of that name.
func TestDescribeChecksTheFixedPath(t *testing.T) {
	for goos, tc := range map[string]struct {
		path string
		kind credstore.Kind
	}{
		"darwin": {credstore.SecurityPath, credstore.KindKeychain},
		"linux":  {credstore.SecretToolPath, credstore.KindSecretService},
	} {
		t.Run(goos, func(t *testing.T) {
			var asked []string
			s := &credstore.Store{Runner: noPATH{execx.NewFake(), t}, Dir: t.TempDir(), GOOS: goos,
				Installed: func(p string) bool { asked = append(asked, p); return true }}
			if got := s.Describe(); got != tc.kind {
				t.Errorf("Describe = %q, want %q", got, tc.kind)
			}
			if len(asked) != 1 || asked[0] != tc.path {
				t.Errorf("Describe asked about %q, want only %s", asked, tc.path)
			}
			s.Installed = func(string) bool { return false }
			if got := s.Describe(); got != credstore.KindFile {
				t.Errorf("without %s, Describe = %q, want the file", tc.path, got)
			}
		})
	}
}

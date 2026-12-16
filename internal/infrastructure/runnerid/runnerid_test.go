package runnerid

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

var (
	push = isolation.For(isolation.EventPush, false)
	pr   = isolation.For(isolation.EventPullRequest, false)
)

// fixture is a box: an environment per policy and a toolchain on disk.
type fixture struct {
	env   map[bool][]string // keyed by Policy.Secrets
	tools map[string]string // name -> path
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{
		env: map[bool][]string{
			true:  {"PATH=/usr/bin", "HOME=/Users/box", "GOFLAGS=-mod=readonly", "GITHUB_TOKEN=ghs_one", "GOCACHE=/cache/trusted"},
			false: {"PATH=/usr/bin", "HOME=/Users/box", "GOFLAGS=-mod=readonly", "GOCACHE=/cache/untrusted", "KILN_ISOLATED=1"},
		},
		tools: map[string]string{},
	}
	for _, name := range []string{"warden", "go", "git"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name+" 1.0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		f.tools[name] = path
	}
	return f
}

func (f *fixture) identity() Identity {
	return Identity{
		KilnVersion: "0.9.0",
		Warden:      "warden",
		Tools:       []string{"go", "git", "node"},
		Platform:    "darwin/arm64",
		Environ:     func(p isolation.Policy) []string { return append([]string(nil), f.env[p.Secrets]...) },
		LookPath: func(name string) (string, error) {
			if path, ok := f.tools[name]; ok {
				return path, nil
			}
			return "", errors.New("not found")
		},
	}
}

// setEnv sets a variable in the environment a push gate runs with.
func (f *fixture) setEnv(kv string) {
	const secrets = true
	name, _, _ := strings.Cut(kv, "=")
	out := []string{}
	for _, e := range f.env[secrets] {
		if n, _, _ := strings.Cut(e, "="); n != name {
			out = append(out, e)
		}
	}
	f.env[secrets] = append(out, kv)
}

func id(t *testing.T, i Identity, p config.Pipeline, policy isolation.Policy) string {
	t.Helper()
	got, err := i.For(p, policy)
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	return got
}

func TestTheSameBoxHasTheSameIdentity(t *testing.T) {
	f := newFixture(t)
	p := config.Default()

	first := id(t, f.identity(), p, push)
	if first == "" || !strings.HasPrefix(first, Prefix) {
		t.Fatalf("identity %q: want a non-empty %q digest", first, Prefix)
	}
	// The environment's order is not part of it.
	f.env[true] = append(f.env[true][2:], f.env[true][:2]...)
	if again := id(t, f.identity(), p, push); again != first {
		t.Errorf("same box, different identity: %s vs %s", first, again)
	}
}

func TestAnyChangeToTheBoxChangesTheIdentity(t *testing.T) {
	base := func(t *testing.T) (*fixture, config.Pipeline, string) {
		f := newFixture(t)
		p := config.Default()
		return f, p, id(t, f.identity(), p, push)
	}
	changes := map[string]func(t *testing.T, f *fixture, p *config.Pipeline, i *Identity){
		"a relevant variable": func(_ *testing.T, f *fixture, _ *config.Pipeline, _ *Identity) {
			f.setEnv("GOFLAGS=-race")
		},
		"a new variable": func(_ *testing.T, f *fixture, _ *config.Pipeline, _ *Identity) {
			f.setEnv("CGO_ENABLED=0")
		},
		"a toolchain binary": func(t *testing.T, f *fixture, _ *config.Pipeline, _ *Identity) {
			if err := os.WriteFile(f.tools["go"], []byte("go 1.1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"the warden binary": func(t *testing.T, f *fixture, _ *config.Pipeline, _ *Identity) {
			if err := os.WriteFile(f.tools["warden"], []byte("warden 2.0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"a toolchain appearing": func(t *testing.T, f *fixture, _ *config.Pipeline, _ *Identity) {
			path := filepath.Join(t.TempDir(), "node")
			if err := os.WriteFile(path, []byte("node\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			f.tools["node"] = path
		},
		"prove.setup": func(_ *testing.T, _ *fixture, p *config.Pipeline, _ *Identity) {
			p.Prove.Setup = "npm ci"
		},
		"prove.nox": func(_ *testing.T, f *fixture, p *config.Pipeline, _ *Identity) {
			p.Prove.Nox = true
		},
		"a service": func(_ *testing.T, _ *fixture, p *config.Pipeline, _ *Identity) {
			p.Services = map[string]config.Service{"db": {Image: "postgres:17"}}
		},
		"kiln's version": func(_ *testing.T, _ *fixture, _ *config.Pipeline, i *Identity) {
			i.KilnVersion = "0.9.1"
		},
		"the platform": func(_ *testing.T, _ *fixture, _ *config.Pipeline, i *Identity) {
			i.Platform = "linux/amd64"
		},
		"a secret appearing": func(_ *testing.T, f *fixture, _ *config.Pipeline, _ *Identity) {
			f.setEnv("NPM_TOKEN=npm_x")
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			f, p, before := base(t)
			i := f.identity()
			change(t, f, &p, &i)
			if after := id(t, i, p, push); after == before {
				t.Errorf("changing %s kept the identity %s", name, before)
			}
		})
	}
}

func TestAnIsolatedGateIsAnotherRunner(t *testing.T) {
	// A same-repo pull request's gate runs without secrets and on the
	// untrusted Go cache, a push's with both. Its tests can behave
	// differently (KILN_ISOLATED skips an integration test), so a proof
	// made in one cannot stand for a run in the other.
	f := newFixture(t)
	if id(t, f.identity(), config.Default(), pr) == id(t, f.identity(), config.Default(), push) {
		t.Fatal("an isolated gate and a gate with secrets share an identity")
	}
}

func TestVolatileVariablesAndSecretValuesDoNotCount(t *testing.T) {
	f := newFixture(t)
	p := config.Default()
	before := id(t, f.identity(), p, push)

	f.setEnv("TERM_SESSION_ID=w0t0p0:1234")
	f.setEnv("SHLVL=3")
	f.setEnv("GITHUB_TOKEN=ghs_rotated")
	f.setEnv("KILN_LOG_LEVEL=debug")
	if after := id(t, f.identity(), p, push); after != before {
		t.Errorf("a terminal, a shell level, a rotated token or a log level changed the identity")
	}
}

func TestTheIdentityNeverCarriesASecretValue(t *testing.T) {
	f := newFixture(t)
	doc, err := f.identity().document(config.Default(), push)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc), "ghs_one") {
		t.Errorf("the hashed document holds a token value: %s", doc)
	}
	if !strings.Contains(string(doc), "GITHUB_TOKEN") {
		t.Errorf("the hashed document does not record the token's presence: %s", doc)
	}
}

func TestAnUnreadableToolchainIsNoIdentity(t *testing.T) {
	f := newFixture(t)
	if err := os.Chmod(f.tools["go"], 0o000); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads anything")
	}
	if _, err := f.identity().For(config.Default(), push); err == nil {
		t.Fatal("an unreadable go binary still produced an identity")
	}
}

func TestAMissingWardenIsNoIdentity(t *testing.T) {
	f := newFixture(t)
	delete(f.tools, "warden")
	if _, err := f.identity().For(config.Default(), push); err == nil {
		t.Fatal("no warden binary, still an identity")
	}
}

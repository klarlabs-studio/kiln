package execx

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseConfineMode(t *testing.T) {
	for in, want := range map[string]ConfineMode{
		"": ConfineAuto, "auto": ConfineAuto, "Required": ConfineRequired,
		"on": ConfineRequired, "off": ConfineOff, "0": ConfineOff,
	} {
		if got, err := ParseConfineMode(in); err != nil || got != want {
			t.Errorf("ParseConfineMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	// A typo must not quietly mean "off".
	if _, err := ParseConfineMode("of"); err == nil {
		t.Error("an unknown mode must be an error")
	}
}

// linkedWorktree fakes the .git file `git worktree add` writes.
func linkedWorktree(t *testing.T) (root, common, private string) {
	t.Helper()
	common = filepath.Join(t.TempDir(), "clone", ".git")
	private = filepath.Join(common, "worktrees", "wt1")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root = t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+private+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, common, private
}

func TestPlanWritesOnlyTheWorktreeTheScratchAndWhatItIsGiven(t *testing.T) {
	root, common, private := linkedWorktree(t)
	c := Confinement{Root: root, Writable: []string{"/var/kiln/go-build-untrusted"}}

	p, err := c.plan("/usr/bin/sh", []string{"-c", "true"}, []string{"PATH=/usr/bin"}, "/tmp/scratch", "/home/op")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{root, "/tmp/scratch", "/var/kiln/go-build-untrusted", private}
	if !slices.Equal(p.RW, want) {
		t.Errorf("RW = %q, want %q", p.RW, want)
	}
	// The shared git directory is read, never written: a hook or config a
	// fork writes there runs in the next trusted run (#141).
	if !slices.Contains(p.RO, common) || slices.Contains(p.RW, common) {
		t.Errorf("git common dir %s must be read-only: RO=%q", common, p.RO)
	}
}

func TestPlanNeverGrantsTheHomeDirectory(t *testing.T) {
	root := t.TempDir()
	env := []string{"PATH=/home/op/.local/bin:/home/op:/home:/:relative/bin:/usr/bin"}

	p, err := Confinement{Root: root}.plan("/usr/bin/sh", nil, env, "/tmp/s", "/home/op")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"/home/op", "/home", "/", "relative/bin"} {
		if slices.Contains(p.RO, bad) || slices.Contains(p.RW, bad) {
			t.Errorf("plan grants %s, which opens the operator's files again", bad)
		}
	}
	if !slices.Contains(p.RO, "/home/op/.local/bin") {
		t.Error("a PATH directory under home is where tools live; it should be readable")
	}
}

func TestPlanRefusesAWritableOrExtraReadThatContainsHome(t *testing.T) {
	if _, err := (Confinement{Root: t.TempDir(), Writable: []string{"/home"}}).plan("/bin/sh", nil, nil, "/tmp/s", "/home/op"); err == nil {
		t.Error("a writable grant above home must be refused")
	}
	t.Setenv(confineReadEnv, "/srv/tools:/home/op")
	if _, err := (Confinement{Root: t.TempDir()}).plan("/bin/sh", nil, nil, "/tmp/s", "/home/op"); err == nil {
		t.Errorf("%s naming home must be refused", confineReadEnv)
	}
	t.Setenv(confineReadEnv, "/srv/tools")
	p, err := (Confinement{Root: t.TempDir()}).plan("/bin/sh", nil, nil, "/tmp/s", "/home/op")
	if err != nil || !slices.Contains(p.RO, "/srv/tools") {
		t.Errorf("%s should add a read-only path: %q, %v", confineReadEnv, p.RO, err)
	}
}

func TestPlanRefusesARelativeRoot(t *testing.T) {
	if _, err := (Confinement{Root: "wt"}).plan("/bin/sh", nil, nil, "/tmp/s", "/home/op"); err == nil {
		t.Error("a relative root must be refused")
	}
}

func TestConfinedEnvMovesHomeAndCachesIntoTheScratch(t *testing.T) {
	env := []string{
		"HOME=/home/op", "TMPDIR=/tmp", "PATH=/usr/bin", "GOPATH=/home/op/go",
		"GOMODCACHE=/home/op/go/pkg/mod", "GOCACHE=/home/op/.cache/go-build",
		"XDG_CONFIG_HOME=/home/op/.config", ConfinedEnv + "=forged",
	}
	got := confinedEnv(env, "/tmp/s", []string{"/var/kiln/untrusted"})

	if lookupEnv(got, "HOME") != "/tmp/s" || lookupEnv(got, "TMPDIR") != "/tmp/s" {
		t.Errorf("HOME/TMPDIR not moved: %q", got)
	}
	for _, name := range []string{"GOPATH", "GOMODCACHE", "GOCACHE", ConfinedEnv} {
		if lookupEnv(got, name) != "" {
			t.Errorf("%s survived: %q", name, got)
		}
	}
	if n := len(slices.DeleteFunc(slices.Clone(got), func(kv string) bool { return !strings.HasPrefix(kv, "HOME=") })); n != 1 {
		t.Errorf("HOME appears %d times; Linux getenv reads the first", n)
	}
	if lookupEnv(got, "XDG_CONFIG_HOME") != "/tmp/s/.config" || lookupEnv(got, "PATH") != "/usr/bin" {
		t.Errorf("env = %q", got)
	}

	kept := confinedEnv([]string{"GOCACHE=/var/kiln/untrusted"}, "/tmp/s", []string{"/var/kiln/untrusted"})
	if lookupEnv(kept, "GOCACHE") != "/var/kiln/untrusted" {
		t.Errorf("a granted GOCACHE must stay: %q", kept)
	}
}

func TestConfineOffRunsTheCommandAsIs(t *testing.T) {
	t.Setenv(confineModeEnv, "off")
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", `printf %s "${KILN_CONFINED:-none}"`},
		Confine: &Confinement{Root: t.TempDir()},
	})
	if err != nil || res.Stdout != "none" {
		t.Fatalf("Run = %q, %v; want an unconfined run", res.Stdout, err)
	}
}

func TestRequiredConfinementRefusesWithoutLandlock(t *testing.T) {
	if LandlockAvailable() {
		t.Skip("this kernel has Landlock")
	}
	t.Setenv(confineModeEnv, "required")
	_, err := NewSystem().Run(t.Context(), Cmd{Name: "true", Confine: &Confinement{Root: t.TempDir()}})
	if !errors.Is(err, ErrConfineUnavailable) {
		t.Fatalf("err = %v, want ErrConfineUnavailable", err)
	}
}

func TestConfineStatusNamesTheMode(t *testing.T) {
	t.Setenv(confineModeEnv, "off")
	if s := ConfineStatus(); !strings.HasPrefix(s, "off") {
		t.Errorf("ConfineStatus = %q", s)
	}
}

// #345: a run without secrets reads the clone's object store through its
// private repository's alternates. That store is granted read only, never
// writable, and like every grant it must be absolute and not contain home.
func TestPlanGrantsWhatItIsGivenToReadReadOnly(t *testing.T) {
	objects := filepath.Join(t.TempDir(), "clone", ".git", "objects")
	p, err := (Confinement{Root: t.TempDir(), Readable: []string{objects}}).plan("/bin/sh", nil, nil, "/tmp/s", "/home/op")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.RO, objects) {
		t.Errorf("RO %v lacks the clone's object store", p.RO)
	}
	if slices.Contains(p.RW, objects) {
		t.Errorf("the clone's object store is writable: RW %v", p.RW)
	}
	for _, bad := range []string{"objects", "/home"} {
		if _, err := (Confinement{Root: t.TempDir(), Readable: []string{bad}}).plan("/bin/sh", nil, nil, "/tmp/s", "/home/op"); err == nil {
			t.Errorf("a readable %q was accepted", bad)
		}
	}
}

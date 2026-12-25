package procsweep

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// The system's own agents are the running services whose plist root put
// there; a service loaded from anywhere else is not one, and a service that
// is not running has no pid to keep.
func TestTheSystemsOwnAgentsAreKeptByPid(t *testing.T) {
	fake := execx.NewFake().
		On("launchctl print user/450", execx.Response{Stdout: userDomain}).
		On("launchctl print user/450/com.apple.trustd.agent", execx.Response{Stdout: service("/System/Library/LaunchAgents/com.apple.trustd.agent.plist")}).
		On("launchctl print user/450/com.apple.mdworker.sizing", execx.Response{Stdout: service("/System/Library/LaunchAgents/com.apple.mdworker.sizing.plist")}).
		On("launchctl print user/450/com.example.planted", execx.Response{Stdout: service("/Users/_kiln-x/Library/LaunchAgents/p.plist")})
	got, err := scheduler(fake, "/System/Library/LaunchAgents/com.apple.trustd.agent.plist",
		"/System/Library/LaunchAgents/com.apple.mdworker.sizing.plist").systemAgents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[706] {
		t.Errorf("kept %v, want only trustd's pid 706", got)
	}
	fake = execx.NewFake().On("launchctl print user/450", execx.Response{ExitCode: 1, Stderr: "boom"})
	if _, err := scheduler(fake).systemAgents(t.Context()); err == nil {
		t.Error("a domain that cannot be read is no answer")
	}
}

func unit(t *testing.T, dir, name, user string) {
	t.Helper()
	body := "<plist><dict><key>Label</key><string>" + name + "</string>"
	if user != "" {
		body += "<key>UserName</key>\n\t<string>" + user + "</string>"
	}
	if err := os.WriteFile(filepath.Join(dir, name+".plist"), []byte(body+"</dict></plist>"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeUnits reads a unit's user from the test's own table, keyed by path;
// a path it does not know cannot be read.
func fakeUnits(users map[string]string) func(context.Context, string) (string, bool, error) {
	return func(_ context.Context, path string) (string, bool, error) {
		u, ok := users[filepath.Base(path)]
		if !ok {
			return "", false, errors.New("cannot parse " + path)
		}
		return u, u != "", nil
	}
}

// A box is alone on its user only when the one box unit that runs as its uid
// is the unit this kiln runs under: kiln run by hand beside the box, or a
// second unit on the uid under any name, is not alone. A unit whose user
// cannot be read or resolved is no answer (#262 review).
func TestABoxIsAloneOnItsUserOnlyWhenItsUnitIsTheOnlyOne(t *testing.T) {
	uids := map[string]int{"_kiln-a": 450, "_kiln-b": 451, "alias-a": 450}
	lookup := func(n string) (int, error) {
		if u, ok := uids[n]; ok {
			return u, nil
		}
		return 0, errors.New("unknown user " + n)
	}
	dir := t.TempDir()
	users := map[string]string{"de.klarlabs.kiln.a.plist": "_kiln-a", "de.klarlabs.kiln.b.plist": "_kiln-b", "com.example.root.plist": ""}
	for name := range users {
		unit(t, dir, strings.TrimSuffix(name, ".plist"), "")
	}
	read := fakeUnits(users)
	for own, want := range map[string]bool{"de.klarlabs.kiln.a": true, "": false, "de.klarlabs.kiln.b": false} {
		if alone, err := aloneIn(t.Context(), dir, 450, own, read, lookup); err != nil || alone != want {
			t.Errorf("own unit %q: aloneIn = %v, %v; want %v", own, alone, err, want)
		}
	}
	users["de.klarlabs.kiln.c.plist"] = "alias-a"
	unit(t, dir, "de.klarlabs.kiln.c", "")
	if alone, err := aloneIn(t.Context(), dir, 450, "de.klarlabs.kiln.a", read, lookup); err != nil || alone {
		t.Errorf("aloneIn = %v, %v; want not alone: another box unit runs as uid 450", alone, err)
	}
	users["de.klarlabs.kiln.d.plist"] = "_kiln-gone"
	unit(t, dir, "de.klarlabs.kiln.d", "")
	if _, err := aloneIn(t.Context(), dir, 450, "de.klarlabs.kiln.a", read, lookup); err == nil {
		t.Error("a unit whose user cannot be resolved is no answer")
	}
	unit(t, dir, "de.klarlabs.kiln.e", "")
	if _, err := aloneIn(t.Context(), dir, 450, "de.klarlabs.kiln.a", read, lookup); err == nil {
		t.Error("a unit that cannot be parsed is no answer")
	}
	if _, err := aloneIn(t.Context(), filepath.Join(dir, "missing"), 450, "de.klarlabs.kiln.a", read, lookup); err == nil {
		t.Error("a unit directory that cannot be read is no answer")
	}
}

// A unit's user is read with plutil, which parses XML and binary plists
// alike: a binary unit names its user, one without UserName runs as root,
// and a file plutil cannot parse is an error, never "runs as root".
func TestAUnitsUserIsReadByPlutil(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("plutil is macOS's")
	}
	dir := t.TempDir()
	unit(t, dir, "bin", "_kiln-a")
	bin := filepath.Join(dir, "bin.plist")
	if _, err := execx.NewSystem().Run(t.Context(), execx.Cmd{Name: "plutil", Args: []string{"-convert", "binary1", bin}}); err != nil {
		t.Fatal(err)
	}
	unit(t, dir, "root", "")
	broken := filepath.Join(dir, "broken.plist")
	if err := os.WriteFile(broken, []byte("<plist><dict><key>UserName</key>"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := plutilUser(execx.NewSystem())
	if u, ok, err := read(t.Context(), bin); err != nil || !ok || u != "_kiln-a" {
		t.Errorf("binary unit: %q, %v, %v; want _kiln-a", u, ok, err)
	}
	if u, ok, err := read(t.Context(), filepath.Join(dir, "root.plist")); err != nil || ok || u != "" {
		t.Errorf("unit without UserName: %q, %v, %v; want none", u, ok, err)
	}
	if _, _, err := read(t.Context(), broken); err == nil {
		t.Error("a unit plutil cannot parse is no answer")
	}
}

// A listing without a services block, or one that does not close, cannot
// be read: never an empty list (#262 review).
func TestAServicesBlockThatIsMissingOrOpenIsAnError(t *testing.T) {
	for name, domain := range map[string]string{
		"no block":   "user/450 = {\n\ttype = user\n}\n",
		"not closed": "user/450 = {\n\tservices = {\n\t\t     706      - \tcom.apple.trustd.agent\n",
	} {
		if got, err := runningServices(domain); err == nil {
			t.Errorf("%s: runningServices = %v, want an error", name, got)
		}
	}
}

// The engine is found by the process serving its pinned socket.
func TestTheEnginesPeerIsTheProcessServingItsSocket(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	// A unix socket's path is short (104 bytes on macOS): t.TempDir is too long.
	dir, err := os.MkdirTemp("/tmp", "kps")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		if c, err := l.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	pid, pinned, err := enginePeer(t.Context(), "unix://"+path, "")
	if err != nil || !pinned || pid != os.Getpid() {
		t.Errorf("enginePeer = %d, %v, %v; want this process %d", pid, pinned, err, os.Getpid())
	}
	for _, tc := range []struct{ host, unresolved string }{{"unix://" + path + ".gone", ""}, {"tcp://127.0.0.1:2375", ""}, {"", "not pinned yet"}} {
		if _, pinned, err := enginePeer(t.Context(), tc.host, tc.unresolved); err == nil || !pinned {
			t.Errorf("enginePeer(%q, %q) = pinned %v, err %v; want a pinned engine that cannot be read", tc.host, tc.unresolved, pinned, err)
		}
	}
	if _, pinned, err := enginePeer(t.Context(), "", ""); err != nil || pinned {
		t.Errorf("no engine: pinned %v, err %v", pinned, err)
	}
}

// Only a running service has a pid to keep: one launchd lists with pid 0
// is not running.
func TestOnlyRunningServicesHaveAPid(t *testing.T) {
	got, err := runningServices(userDomain)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[706] != "com.apple.trustd.agent" {
		t.Errorf("runningServices = %v, want only trustd at 706", got)
	}
}

// The unit this kiln runs under is the one launchd names, and only when
// launchd started it: by hand, or under another program, there is none.
func TestOwnUnitIsTheOneLaunchdStartedThisKilnUnder(t *testing.T) {
	env := func(v string) func(string) string { return func(string) string { return v } }
	for _, tc := range []struct {
		label string
		ppid  int
		want  string
	}{
		{"de.klarlabs.kiln.a", 1, "de.klarlabs.kiln.a"},
		{"de.klarlabs.kiln.a", 4242, ""},
		{"", 1, ""},
		{"com.apple.Terminal", 1, ""},
	} {
		if got := ownUnit(env(tc.label), tc.ppid); got != tc.want {
			t.Errorf("ownUnit(%q, %d) = %q, want %q", tc.label, tc.ppid, got, tc.want)
		}
	}
}

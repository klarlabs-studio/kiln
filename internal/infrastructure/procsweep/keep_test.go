package procsweep

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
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

// A box is alone on its user when at most one box unit runs as its uid;
// another kiln unit on the same uid, under any name, is not alone, and a
// user that cannot be resolved is no answer.
func TestABoxIsAloneOnItsUserOnlyWhenNoOtherBoxUnitRunsAsIt(t *testing.T) {
	uids := map[string]int{"_kiln-a": 450, "_kiln-b": 451, "alias-a": 450}
	lookup := func(n string) (int, error) {
		if u, ok := uids[n]; ok {
			return u, nil
		}
		return 0, errors.New("unknown user " + n)
	}
	dir := t.TempDir()
	unit(t, dir, "de.klarlabs.kiln.a", "_kiln-a")
	unit(t, dir, "de.klarlabs.kiln.b", "_kiln-b")
	unit(t, dir, "com.example.root", "")
	if alone, err := aloneIn(dir, 450, lookup); err != nil || !alone {
		t.Errorf("aloneIn = %v, %v; want alone", alone, err)
	}
	unit(t, dir, "de.klarlabs.kiln.c", "alias-a")
	if alone, err := aloneIn(dir, 450, lookup); err != nil || alone {
		t.Errorf("aloneIn = %v, %v; want not alone: another box unit runs as uid 450", alone, err)
	}
	unit(t, dir, "de.klarlabs.kiln.d", "_kiln-gone")
	if _, err := aloneIn(dir, 450, lookup); err == nil {
		t.Error("a unit whose user cannot be resolved is no answer")
	}
	if _, err := aloneIn(filepath.Join(dir, "missing"), 450, lookup); err == nil {
		t.Error("a unit directory that cannot be read is no answer")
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
	got := runningServices(userDomain)
	if len(got) != 1 || got[706] != "com.apple.trustd.agent" {
		t.Errorf("runningServices = %v, want only trustd at 706", got)
	}
}

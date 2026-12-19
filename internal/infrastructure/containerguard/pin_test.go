package containerguard

import (
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

func getenv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// Resolve, at install only, is DOCKER_HOST when the shell sets it, else the
// current context's endpoint.
func TestResolveTakesTheInstallingShellsEngine(t *testing.T) {
	ctx := func(name, host string) *execx.Fake {
		return execx.NewFake().On("docker context inspect", execx.Response{
			Stdout: `{"Name":"` + name + `","Endpoints":{"docker":{"Host":"` + host + `","SkipTLSVerify":false}}}` + "\n"})
	}
	for name, c := range map[string]struct {
		runner *execx.Fake
		env    map[string]string
		want   string
	}{
		"DOCKER_HOST":         {execx.NewFake(), map[string]string{"DOCKER_HOST": "tcp://10.0.0.5:2376"}, "tcp://10.0.0.5:2376"},
		"a context":           {ctx("colima", "unix:///Users/_kiln/.colima/default/docker.sock"), nil, "unix:///Users/_kiln/.colima/default/docker.sock"},
		"the default context": {ctx("default", DefaultHost), nil, DefaultHost},
		"no docker":           {execx.NewFake().Absent("docker"), nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Resolve(t.Context(), c.runner, getenv(c.env))
			if err != nil || got != c.want {
				t.Errorf("Resolve = %q, %v, want %q", got, err, c.want)
			}
			if c.env["DOCKER_HOST"] != "" && c.runner.Ran("docker") {
				t.Errorf("DOCKER_HOST set, and kiln still asked docker: %v", c.runner.Lines())
			}
		})
	}
}

// A context kiln cannot read at install is an error, never no engine.
func TestResolveThatCannotReadTheContextFails(t *testing.T) {
	for name, f := range map[string]*execx.Fake{
		"fails":   execx.NewFake().On("docker context inspect", execx.Response{ExitCode: 1, Stderr: "context \"gone\" does not exist"}),
		"garbled": execx.NewFake().On("docker context inspect", execx.Response{Stdout: "not json"}),
		"no host": execx.NewFake().On("docker context inspect", execx.Response{Stdout: `{"Name":"odd","Endpoints":{}}`}),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := Resolve(t.Context(), f, getenv(nil)); err == nil {
				t.Errorf("Resolve = %q, want an error", got)
			}
		})
	}
}

// Boot takes the unit's DOCKER_HOST, checked against the engine install
// recorded, and never a context (#268 re-review): a run that switches
// currentContext and forces a restart does not re-pin the box.
func TestPinnedIsTheUnitsEngineAlone(t *testing.T) {
	colima := "unix:///Users/_kiln/.colima/default/docker.sock"
	for name, c := range map[string]struct {
		env        map[string]string
		want       Engine
		unresolved bool
	}{
		"recorded":         {map[string]string{"DOCKER_HOST": colima, RecordVar: colima, tickVar: "5m"}, Engine{Host: colima, Declared: true}, false},
		"recorded default": {map[string]string{"DOCKER_HOST": DefaultHost, RecordVar: DefaultHost, tickVar: "5m"}, Engine{Host: DefaultHost}, false},
		"recorded none":    {map[string]string{RecordVar: NoEngine, tickVar: "5m"}, Engine{}, false},
		"host changed":     {map[string]string{"DOCKER_HOST": DefaultHost, RecordVar: colima, tickVar: "5m"}, Engine{}, true},
		"host dropped":     {map[string]string{RecordVar: colima, tickVar: "5m"}, Engine{}, true},
		"host added":       {map[string]string{"DOCKER_HOST": colima, RecordVar: NoEngine, tickVar: "5m"}, Engine{}, true},
		"older unit":       {map[string]string{"DOCKER_HOST": colima, tickVar: "5m"}, Engine{}, true},
		"by hand, a host":  {map[string]string{"DOCKER_HOST": colima}, Engine{Host: colima, Declared: true}, false},
		"by hand, none":    {nil, Engine{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			got := Pinned(getenv(c.env))
			if c.unresolved {
				if got.Unresolved == "" || got.Host != "" {
					t.Errorf("Pinned = %+v, want it unresolved", got)
				}
				return
			}
			if got != c.want {
				t.Errorf("Pinned = %+v, want %+v", got, c.want)
			}
		})
	}
}

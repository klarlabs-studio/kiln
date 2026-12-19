package containerguard

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

func getenv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// Pin resolves the engine a box's runs reach, once, at boot: DOCKER_HOST
// when the unit sets it, otherwise the current context's endpoint. A
// context other than the default, or DOCKER_HOST, is an engine the box
// declared: once pinned, it refuses while it cannot be reached (#268
// review).
func TestPinResolvesTheEngineAtBoot(t *testing.T) {
	ctx := func(name, host string) *execx.Fake {
		return execx.NewFake().On("docker context inspect", execx.Response{
			Stdout: `{"Name":"` + name + `","Endpoints":{"docker":{"Host":"` + host + `","SkipTLSVerify":false}}}` + "\n"})
	}
	for name, c := range map[string]struct {
		runner *execx.Fake
		env    map[string]string
		want   Engine
	}{
		"DOCKER_HOST": {execx.NewFake(), map[string]string{"DOCKER_HOST": "tcp://10.0.0.5:2376"},
			Engine{Host: "tcp://10.0.0.5:2376", Declared: true}},
		"a context": {ctx("colima", "unix:///Users/_kiln/.colima/default/docker.sock"), nil,
			Engine{Host: "unix:///Users/_kiln/.colima/default/docker.sock", Declared: true}},
		"the default context": {ctx("default", "unix:///var/run/docker.sock"), nil,
			Engine{Host: "unix:///var/run/docker.sock"}},
		"no docker": {execx.NewFake().Absent("docker"), nil, Engine{}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Pin(t.Context(), c.runner, getenv(c.env)); got != c.want {
				t.Errorf("Pin = %+v, want %+v", got, c.want)
			}
			if c.env["DOCKER_HOST"] != "" && c.runner.Ran("docker") {
				t.Errorf("DOCKER_HOST set, and kiln still asked docker: %v", c.runner.Lines())
			}
		})
	}
}

// A context kiln cannot read at boot is no engine it may ignore: trusted
// runs refuse, saying why.
func TestPinThatCannotReadTheContextIsUnresolved(t *testing.T) {
	for name, f := range map[string]*execx.Fake{
		"fails":   execx.NewFake().On("docker context inspect", execx.Response{ExitCode: 1, Stderr: "context \"gone\" does not exist"}),
		"garbled": execx.NewFake().On("docker context inspect", execx.Response{Stdout: "not json"}),
		"no host": execx.NewFake().On("docker context inspect", execx.Response{Stdout: `{"Name":"odd","Endpoints":{}}`}),
	} {
		t.Run(name, func(t *testing.T) {
			got := Pin(t.Context(), f, getenv(nil))
			if got.Unresolved == "" || got.Host != "" || !strings.Contains(got.Unresolved, "context") {
				t.Errorf("Pin = %+v, want it unresolved, saying why", got)
			}
		})
	}
}

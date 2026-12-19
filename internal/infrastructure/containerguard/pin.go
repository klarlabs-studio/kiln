package containerguard

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Engine is the docker engine a box's runs reach, pinned when kiln boots
// (#268 review). The check then asks it alone, through a configuration of
// kiln's own: a run can rewrite ~/.docker/config.json's currentContext to
// an engine with nothing on it, and a check that followed the switch would
// see no container and let a trusted run start.
type Engine struct {
	// Host is the endpoint the check asks, as DOCKER_HOST takes it. Empty:
	// the docker CLI's own default.
	Host string
	// Declared is true for an engine the box chose: DOCKER_HOST, or a
	// context other than the default. It refuses while it cannot be
	// reached: a run can unlink its socket, and its containers keep
	// running. Only the default engine, which a box never chose, being
	// down means no container.
	Declared bool
	// Unresolved, when set, says why kiln could not pin the engine at boot.
	// Trusted runs then refuse: kiln cannot tell which engine a run reached.
	Unresolved string
}

// Pin resolves the engine a box's runs reach: DOCKER_HOST when the unit
// sets it, else the current context's endpoint, read with the box's own
// environment and configuration once, at boot, before any run of this
// kiln. No docker CLI pins nothing: no engine was configured.
func Pin(ctx context.Context, runner execx.Runner, getenv func(string) string) Engine {
	if host := getenv("DOCKER_HOST"); host != "" {
		return Engine{Host: host, Declared: true}
	}
	if _, err := runner.LookPath("docker"); err != nil {
		return Engine{}
	}
	// Reading the context asks no engine; a CLI that hangs on it is one
	// kiln cannot read.
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	res, err := runner.Run(ctx, execx.Cmd{Name: "docker", Args: []string{"context", "inspect", "--format", "{{json .}}"}})
	if err != nil {
		return Engine{Unresolved: fmt.Sprintf("docker context inspect: %v", err)}
	}
	var c struct {
		Name      string
		Endpoints map[string]struct{ Host string }
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &c); err != nil {
		return Engine{Unresolved: fmt.Sprintf("docker context inspect gave no context kiln can read: %v", err)}
	}
	host := c.Endpoints["docker"].Host
	if host == "" {
		return Engine{Unresolved: fmt.Sprintf("docker context %q names no docker endpoint", c.Name)}
	}
	return Engine{Host: host, Declared: c.Name != "default"}
}

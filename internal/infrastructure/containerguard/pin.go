package containerguard

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

const (
	// RecordVar is the unit variable `kiln box install` records the engine
	// it pinned in: an endpoint as DOCKER_HOST takes it, or NoEngine.
	RecordVar = "KILN_DOCKER_ENGINE"
	// NoEngine records a box installed where docker had no CLI.
	NoEngine = "none"
	// DefaultHost is the docker CLI's own default endpoint on macOS and
	// Linux: an engine nobody chose for the box.
	DefaultHost = "unix:///var/run/docker.sock"
	// tickVar is set in every unit `kiln box install` writes.
	tickVar = "KILN_TICK_EVERY"
)

// Engine is the docker engine a box's runs reach (#268 review). The check
// asks it alone, through a configuration of kiln's own: a run can rewrite
// ~/.docker/config.json's currentContext to an engine with nothing on it,
// and a check that followed the switch would see no container.
type Engine struct {
	// Host is the endpoint the check asks, as DOCKER_HOST takes it. Empty:
	// the docker CLI's own default.
	Host string
	// Declared is true for an engine the box chose: anything but the
	// default endpoint. It refuses while it cannot be reached: a run can
	// unlink its socket, and its containers keep running. Only the default
	// engine, which a box never chose, being down means no container.
	Declared bool
	// Unresolved, when set, says why kiln cannot tell which engine the box
	// was installed with. Trusted runs then refuse.
	Unresolved string
}

// Resolve is the engine a box installed now reaches: DOCKER_HOST when set,
// else the current context's endpoint, read with the installing shell's
// environment and configuration. "" means no docker CLI. Only `kiln box
// install` asks it; it writes the answer into the unit (DOCKER_HOST and
// RecordVar), and boot never resolves a context (Pinned).
func Resolve(ctx context.Context, runner execx.Runner, getenv func(string) string) (string, error) {
	if host := getenv("DOCKER_HOST"); host != "" {
		return host, nil
	}
	if _, err := runner.LookPath("docker"); err != nil {
		return "", nil
	}
	// Reading the context asks no engine; a CLI that hangs on it is one
	// kiln cannot read.
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	res, err := runner.Run(ctx, execx.Cmd{Name: "docker", Args: []string{"context", "inspect", "--format", "{{json .}}"}})
	if err != nil {
		return "", fmt.Errorf("docker context inspect: %w", err)
	}
	var c struct {
		Name      string
		Endpoints map[string]struct{ Host string }
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &c); err != nil {
		return "", fmt.Errorf("docker context inspect gave no context kiln can read: %w", err)
	}
	host := c.Endpoints["docker"].Host
	if host == "" {
		return "", fmt.Errorf("docker context %q names no docker endpoint", c.Name)
	}
	return host, nil
}

// Pinned is the engine a booting kiln asks, from its unit's environment
// alone: DOCKER_HOST, checked against the engine `kiln box install`
// recorded (RecordVar). It never reads a docker context: the box user's
// config.json is the run's to rewrite, and a restart must not re-pin.
//
// A unit without a record that `kiln box install` wrote (KILN_TICK_EVERY)
// predates the record and refuses until the box is installed again. Kiln
// started by hand, with neither, asks DOCKER_HOST or the default endpoint.
func Pinned(getenv func(string) string) Engine {
	host, rec := getenv("DOCKER_HOST"), getenv(RecordVar)
	switch {
	case rec == "" && getenv(tickVar) != "":
		return Engine{Unresolved: fmt.Sprintf("the box's unit records no docker engine (%s): it was installed "+
			"before kiln pinned one; run kiln box install again", RecordVar)}
	case rec == "" && host == "":
		return Engine{}
	case rec == "":
		return Engine{Host: host, Declared: host != DefaultHost}
	case rec == NoEngine && host == "":
		return Engine{}
	case host != rec:
		return Engine{Unresolved: fmt.Sprintf("DOCKER_HOST %q is not the engine kiln box install pinned (%s=%s)",
			host, RecordVar, rec)}
	default:
		return Engine{Host: rec, Declared: rec != DefaultHost}
	}
}

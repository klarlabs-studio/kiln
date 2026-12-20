package cli

import (
	"context"
	"fmt"
	"os"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// resolveDocker is the docker engine the installing shell reaches:
// DOCKER_HOST, else its current context's endpoint; "" without a docker
// CLI. A test stands its own in.
var resolveDocker = func(ctx context.Context) (string, error) {
	return containerguard.Resolve(ctx, execx.NewSystem(), os.Getenv)
}

// pinDocker writes the engine the box reaches into its unit, once, here:
// DOCKER_HOST, and the record boot checks it against. Boot never reads a
// docker context, which the box user's runs can switch before they force
// a restart (#262, review of #268). The unit's DOCKER_CONTEXT is dropped:
// DOCKER_HOST decides.
func (a *agent) pinDocker(ctx context.Context) error {
	host, err := resolveDocker(ctx)
	if err != nil {
		return fmt.Errorf("cannot tell which docker engine the box reaches (%w); set DOCKER_HOST to it and install again", err)
	}
	delete(a.env, "DOCKER_CONTEXT")
	if host == "" {
		delete(a.env, "DOCKER_HOST")
		a.env[containerguard.RecordVar] = containerguard.NoEngine
		return nil
	}
	if err := printable("DOCKER_HOST", host); err != nil {
		return err
	}
	a.env["DOCKER_HOST"] = host
	a.env[containerguard.RecordVar] = host
	return nil
}

// pinBoxUserDocker records the box user's engine in its unit, which root
// owns: the DOCKER_HOST the unit keeps, the default socket the script
// checks the box user reaches, or none with --without-docker. The
// operator's record never carries over.
func pinBoxUserDocker(env map[string]string, withoutDocker bool) {
	delete(env, "DOCKER_CONTEXT")
	switch {
	case withoutDocker:
		delete(env, "DOCKER_HOST")
		env[containerguard.RecordVar] = containerguard.NoEngine
	case env["DOCKER_HOST"] != "":
		env[containerguard.RecordVar] = env["DOCKER_HOST"]
	default:
		env["DOCKER_HOST"] = containerguard.DefaultHost
		env[containerguard.RecordVar] = containerguard.DefaultHost
	}
}

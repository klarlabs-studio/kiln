package cli

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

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
	// A reinstall keeps the engine the unit pinned unless the installing
	// shell names one: a shell on another docker context does not move the
	// box (#381).
	shellHost := os.Getenv("DOCKER_HOST")
	if a.keptEngine != "" && shellHost == "" {
		delete(a.env, "DOCKER_CONTEXT")
		a.env[containerguard.RecordVar] = a.keptEngine
		if a.keptEngine == containerguard.NoEngine {
			delete(a.env, "DOCKER_HOST")
		} else {
			a.env["DOCKER_HOST"] = a.keptEngine
		}
		return nil
	}
	host, err := resolveDocker(ctx)
	if err != nil {
		return fmt.Errorf("cannot tell which docker engine the box reaches (%w); set DOCKER_HOST to it and install again", err)
	}
	// The installed unit's environment: the plist, or on Linux the service
	// beside the timer, which carries it (the timer has none).
	if old, err := unitEnvironment(a.installedPath()); err == nil {
		if err := checkLeftEngine(ctx, old, map[string]string{"DOCKER_HOST": host}, a.repo, a.leftEngineGone); err != nil {
			return err
		}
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
	if a.keptEngine != "" && a.keptEngine != host {
		a.notes = append(a.notes, fmt.Sprintf("the docker engine: this shell's DOCKER_HOST %s replaces the unit's %s",
			host, a.keptEngine))
	}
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

// leftEngineClean is the container guard asked about an engine a box
// leaves. A test stands its own in.
var leftEngineClean = func(ctx context.Context, e containerguard.Engine, repo string) error {
	return (&containerguard.Guard{Runner: execx.NewSystem(), Engine: e}).Clean(ctx, repo)
}

// checkLeftEngine asks the engine a box leaves, the one its installed
// unit (oldEnv) reaches, when the new unit (newEnv) names another: once it
// does, nothing checks that engine, and a container left there that can
// write the box's files (repo, the guard's own test) keeps doing so. It
// refuses while one runs, or while kiln cannot see into that engine. A
// unit from before the pin (no record, no DOCKER_HOST) reached the
// installing shell's current context, which is what docker resolves now.
//
// gone is the operator's word that the engine is gone for good (Docker
// Desktop removed, the VM deleted), so it can never be started to be
// checked: it is taken only while nothing answers on the engine's socket.
func checkLeftEngine(ctx context.Context, oldEnv, newEnv map[string]string, repo string, gone bool) error {
	left := oldEnv["DOCKER_HOST"]
	switch rec := oldEnv[containerguard.RecordVar]; {
	case rec == containerguard.NoEngine:
		return nil
	case rec == "" && left == "":
		host, err := resolveDocker(ctx)
		if err != nil {
			return fmt.Errorf("cannot tell which docker engine the box leaves (%w)", err)
		}
		if host == "" {
			return nil
		}
		left = host
	case left == "":
		left = rec
	}
	if left == newEnv["DOCKER_HOST"] {
		return nil
	}
	if gone {
		if engineAnswers(ctx, left) {
			return fmt.Errorf("--left-engine-gone: the docker engine %s still answers, so it is not gone: "+
				"install again without the flag, and kiln checks it", left)
		}
		return nil
	}
	e := containerguard.Engine{Host: left, Declared: left != containerguard.DefaultHost}
	if err := leftEngineClean(ctx, e, repo); err != nil {
		return fmt.Errorf("the box leaves the docker engine %s, which nothing checks once its unit names another: %w; "+
			"stop and remove what runs there that can write the box's files, or start that engine so kiln can "+
			"look into it, then install again. If that engine is gone for good (Docker Desktop removed, its VM "+
			"deleted), install again with --left-engine-gone", left, err)
	}
	return nil
}

// engineAnswers reports whether anything accepts a connection on host's
// socket or address, within a second.
func engineAnswers(ctx context.Context, host string) bool {
	network, addr := "unix", strings.TrimPrefix(host, "unix://")
	if rest, ok := strings.CutPrefix(host, "tcp://"); ok {
		network, addr = "tcp", rest
	} else if !strings.HasPrefix(host, "unix://") {
		return true // a scheme kiln cannot dial: never taken for gone
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

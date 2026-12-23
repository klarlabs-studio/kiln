package cli

import (
	"fmt"
	"os/user"
	"path/filepath"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// boxDockerHost checks an engine named for a box user (ADR 0017): the
// default socket, which root controls, or a unix socket in the box user's
// own home, where the engine that user starts (colima, Lima) puts it. Any
// other place would be an engine someone else owns or could replace. The
// check is lexical: it guards against the operator's mistake, not against
// the box user, who could link a path in its home elsewhere but controls
// its own engine anyway.
func boxDockerHost(host, boxHome string) error {
	if host == containerguard.DefaultHost {
		return nil
	}
	if err := printable("--docker-host", host); err != nil {
		return err
	}
	path, ok := strings.CutPrefix(host, "unix://")
	switch {
	case !ok:
		return fmt.Errorf("--docker-host %q is not a unix socket (unix:///…)", host)
	case !filepath.IsAbs(path) || filepath.Clean(path) != path:
		return fmt.Errorf("--docker-host %q is not a clean absolute socket path", host)
	case path == boxHome || !withinDir(path, boxHome):
		return fmt.Errorf("--docker-host %q is not in the box user's home %s: use the socket of an engine "+
			"the box user starts (colima or Lima, as that user), or %s", host, boxHome, containerguard.DefaultHost)
	}
	return nil
}

// boxUserHome is a user's home directory. A test stands in its own.
var boxUserHome = func(name string) (string, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

// repin prints the root steps that point a box running as its own user at
// another engine (ADR 0017): DOCKER_HOST and the record boot checks it
// against, in the box's system unit, and nothing else. kiln never runs
// them: the unit is root's. host none removes the engine.
func (a *agent) repin(io IO, host string) error {
	if host == "" {
		return failWith(ExitUsage, "kiln box repin needs --docker-host: the box user's engine socket, or none")
	}
	unit := daemonUnitFor(a.label)
	if unit == "" {
		return failWith(ExitConfig, "no system unit for %s: repin is for a box that runs as its own user "+
			"(kiln box install --user); a box that runs as you takes its engine from `kiln box install`", a.label)
	}
	runAs, err := unitUser(unit)
	if err != nil || runAs == "" {
		return failWith(ExitConfig, "cannot read which user %s runs as", unit)
	}
	workdir, err := unitWorkdir(unit)
	if err != nil || workdir == "" {
		return failWith(ExitConfig, "cannot read the checkout of %s", unit)
	}
	// The label comes from the checkout's name, which two checkouts can
	// share: the unit must be this checkout's.
	if !sameDir(workdir, a.repo) {
		return failWith(ExitConfig, "the system unit %s is the box of %s, not of %s: two checkouts share the name %s",
			unit, workdir, a.repo, filepath.Base(a.repo))
	}
	env, err := unitEnvironment(unit)
	if err != nil {
		return failWith(ExitConfig, "cannot read the environment of %s", unit)
	}
	record := host
	if host == containerguard.NoEngine {
		host = ""
	} else {
		home, err := boxUserHome(runAs)
		if err != nil {
			return failWith(ExitConfig, "cannot find the home of %s: %v", runAs, err)
		}
		if err := boxDockerHost(host, home); err != nil {
			return wrapExit(ExitUsage, err)
		}
	}

	io.printf("%s runs as %s from the system unit %s.\n", a.label, runAs, unit)
	io.print("Pointing it at another engine changes that unit, which is root's; kiln never uses root.\n")
	printOldEngineCheck(io, runAs, env)
	io.print("Then run:\n")
	if strings.HasSuffix(unit, ".plist") {
		// An empty DOCKER_HOST is no engine to kiln, and -replace works
		// whether or not the key is there: no step stops halfway.
		io.printf("  sudo /usr/bin/plutil -replace EnvironmentVariables.DOCKER_HOST -string %s %s\n", sq(host), sq(unit))
		io.printf("  sudo /usr/bin/plutil -replace EnvironmentVariables.%s -string %s %s\n", containerguard.RecordVar, sq(record), sq(unit))
		io.printf("  sudo /usr/bin/plutil -lint %s\n", sq(unit))
		// The restart waits for a tick in flight: the tick's lock is taken
		// as the box user, since root never opens a path in the checkout,
		// where the box user could put a link. Root only calls launchctl,
		// once the lock holder says it holds it.
		io.print("  sudo -v\n")
		io.printf("  sudo -u %s /usr/bin/lockf -k -t 1800 %s /bin/sh -c 'echo held; exec /bin/sleep 60' |\n"+
			"    { read -r held && { sudo /bin/launchctl bootout system/%s; sudo /bin/launchctl bootstrap system %s; }; }\n",
			runAs, sq(filepath.Join(workdir, ".kiln", "lock")), a.label, sq(unit))
		io.printf("If the box is off afterwards (sudo /bin/launchctl print system/%s says it finds no such service), "+
			"check the unit with sudo /usr/bin/plutil -lint %s and run the bootstrap line again: "+
			"sudo /bin/launchctl bootstrap system %s\n", a.label, sq(unit), sq(unit))
	} else {
		dir := unit + ".d"
		conf := "[Service]\n" + systemdEnvironment("DOCKER_HOST", host) + "\n" +
			systemdEnvironment(containerguard.RecordVar, record) + "\n"
		io.printf("  sudo /bin/mkdir -p -m 755 %s\n", sq(dir))
		io.printf("  printf '%%s' %s | sudo /usr/bin/tee %s >/dev/null\n", sq(conf), sq(filepath.Join(dir, "kiln-docker.conf")))
		io.print("  sudo /bin/systemctl daemon-reload\n")
	}
	io.print("The box's next tick uses that engine; its trusted runs wait while it does not answer.\n")
	return nil
}

// printOldEngineCheck prints, as the box user, the listing of what still
// runs on the engine the unit names now: containers left there keep their
// mounts, and after the repin nothing checks that engine. Nothing to list
// for a box that recorded none.
func printOldEngineCheck(io IO, runAs string, env map[string]string) {
	old := env["DOCKER_HOST"]
	if old == "" {
		if env[containerguard.RecordVar] == containerguard.NoEngine {
			return
		}
		old = containerguard.DefaultHost
	}
	io.print("First, as the box user, list what still runs on its current engine:\n")
	io.printf("  sudo -H -u %s /usr/bin/env PATH=%s DOCKER_HOST=%s docker ps --all --format '{{.ID}} {{.Names}} {{.Status}}'\n",
		runAs, sq(env["PATH"]), sq(old))
	io.print("It must list no container before you go on: stop and remove them first (docker rm -f, as the box user, " +
		"with the same DOCKER_HOST). Once the unit names another engine, nothing checks this one, " +
		"and a container left there keeps its mounts.\n")
}

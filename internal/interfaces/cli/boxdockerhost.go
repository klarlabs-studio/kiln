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
// other place would be an engine someone else owns or could replace.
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
	io.print("Pointing it at another engine changes that unit, which is root's; kiln never uses root. Run:\n")
	if strings.HasSuffix(unit, ".plist") {
		if host == "" {
			io.printf("  sudo /usr/bin/plutil -remove EnvironmentVariables.DOCKER_HOST %s\n", sq(unit))
		} else {
			io.printf("  sudo /usr/bin/plutil -replace EnvironmentVariables.DOCKER_HOST -string %s %s\n", sq(host), sq(unit))
		}
		io.printf("  sudo /usr/bin/plutil -replace EnvironmentVariables.%s -string %s %s\n", containerguard.RecordVar, sq(record), sq(unit))
		io.printf("  sudo /usr/bin/plutil -lint %s\n", sq(unit))
		io.printf("  sudo /usr/bin/lockf -k -t 1800 %s /bin/launchctl bootout system/%s\n",
			sq(filepath.Join(workdir, ".kiln", "lock")), a.label)
		io.printf("  sudo /bin/launchctl bootstrap system %s\n", sq(unit))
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

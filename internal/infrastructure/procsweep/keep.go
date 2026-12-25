package procsweep

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// systemAgents are the pids of the running services in the box user's
// launchd domain that root put there: each one's plist, and every directory
// above it, root's alone. A run cannot load one of these; a service it
// loaded from elsewhere is no system agent, and a scheduled job besides.
func (l jobLister) systemAgents(ctx context.Context) (map[int]bool, error) {
	domain := fmt.Sprintf("user/%d", l.UID)
	res, err := l.Runner.Run(ctx, execx.Cmd{Name: "launchctl", Args: []string{"print", domain}})
	if err != nil {
		var exit *execx.ExitError
		if errors.As(err, &exit) && strings.Contains(res.Stderr+exit.Stderr, "Could not find domain") {
			return map[int]bool{}, nil
		}
		return nil, fmt.Errorf("cannot read launchd's %s domain: %w", domain, err)
	}
	running, err := runningServices(res.Stdout)
	if err != nil {
		return nil, fmt.Errorf("launchd's %s domain: %w", domain, err)
	}
	out := map[int]bool{}
	for pid, label := range running {
		svc, err := l.Runner.Run(ctx, execx.Cmd{Name: "launchctl", Args: []string{"print", domain + "/" + label}})
		if err != nil {
			if gone, gerr := l.goneSince(ctx, domain, label); gerr == nil && gone {
				continue
			}
			return nil, fmt.Errorf("cannot read launchd job %s/%s: %w", domain, label, err)
		}
		if path := plistPath(svc.Stdout); path != "" && l.rootOwned(path) {
			out[pid] = true
		}
	}
	return out, nil
}

// runningServices are the services block's running services, by pid. A
// listing without the block, or whose block does not close, is an error.
func runningServices(domain string) (map[int]string, error) {
	out := map[int]string{}
	in := false
	for line := range strings.SplitSeq(domain, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case !in && trimmed == "services = {":
			in = true
		case in && trimmed == "}":
			return out, nil
		case in:
			f := strings.Fields(trimmed)
			if len(f) < 3 {
				continue
			}
			if pid, err := strconv.Atoi(f[0]); err == nil && pid > 1 {
				out[pid] = f[len(f)-1]
			}
		}
	}
	if in {
		return nil, errors.New("its services block does not close")
	}
	return nil, errors.New("it lists no services block")
}

// boxUnitPrefix names kiln's box units.
const boxUnitPrefix = "de.klarlabs.kiln."

// unitReader reads the user a unit runs as, and whether it names one.
type unitReader func(ctx context.Context, path string) (user string, named bool, err error)

// aloneIn says whether the one box unit in dir that runs as uid is own, the
// unit this kiln runs under: then no other box, and no kiln started by hand
// beside it, can be alive as that user. own is "" outside a unit. A unit it
// cannot read, or whose user it cannot resolve, is an error, never taken as
// another user's.
func aloneIn(ctx context.Context, dir string, uid int, own string, read unitReader, lookup func(string) (int, error)) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	var mine []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, boxUnitPrefix) || !strings.HasSuffix(name, ".plist") {
			continue
		}
		user, named, err := read(ctx, filepath.Join(dir, name))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, fmt.Errorf("unit %s: %w", name, err)
		}
		if !named {
			continue // a unit without UserName runs as root, never as uid
		}
		u, err := lookup(user)
		if err != nil {
			return false, fmt.Errorf("unit %s: %w", name, err)
		}
		if u == uid {
			mine = append(mine, strings.TrimSuffix(name, ".plist"))
		}
	}
	return own != "" && len(mine) == 1 && mine[0] == own, nil
}

// plutilUser reads a unit's UserName with plutil, which parses XML and
// binary plists alike. Only plutil's own "no value at that key path", which
// it says only of a plist it parsed, is a unit without one; anything else
// it cannot read is an error.
func plutilUser(runner execx.Runner) unitReader {
	return func(ctx context.Context, path string) (string, bool, error) {
		if _, err := os.Stat(path); err != nil {
			return "", false, err
		}
		res, err := runner.Run(ctx, execx.Cmd{Name: "plutil", Args: []string{"-extract", "UserName", "raw", "-o", "-", path}})
		if err != nil {
			var exit *execx.ExitError
			if errors.As(err, &exit) && strings.Contains(res.Stdout+res.Stderr+exit.Stderr, "No value at that key path") {
				return "", false, nil
			}
			return "", false, fmt.Errorf("plutil cannot read its UserName: %w", err)
		}
		return strings.TrimSpace(res.Stdout), true, nil
	}
}

// ownUnit is the label of the launchd unit this kiln runs under: launchd
// names it in XPC_SERVICE_NAME, and the unit's program is launchd's child.
// "" outside a unit, by hand or under another program.
func ownUnit(getenv func(string) string, ppid int) string {
	label := getenv("XPC_SERVICE_NAME")
	if ppid != 1 || !strings.HasPrefix(label, boxUnitPrefix) {
		return ""
	}
	return label
}

func lookupUID(name string) (int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(u.Uid)
}

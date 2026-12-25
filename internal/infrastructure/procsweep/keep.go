package procsweep

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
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
	out := map[int]bool{}
	for pid, label := range runningServices(res.Stdout) {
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

// runningServices are the services block's running services, by pid.
func runningServices(domain string) map[int]string {
	out := map[int]string{}
	in := false
	for line := range strings.SplitSeq(domain, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case !in && trimmed == "services = {":
			in = true
		case in && trimmed == "}":
			return out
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
	return out
}

// boxUnitPrefix names kiln's box units.
const boxUnitPrefix = "de.klarlabs.kiln."

var unitUserName = regexp.MustCompile(`<key>UserName</key>\s*<string>([^<]*)</string>`)

// aloneIn says whether at most one box unit in dir runs as uid: this box's
// own. A unit it cannot read, or whose user it cannot resolve, is an error,
// never taken as another user's.
func aloneIn(dir string, uid int, lookup func(name string) (int, error)) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	n := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, boxUnitPrefix) || !strings.HasSuffix(name, ".plist") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // a root-owned unit, read only
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, err
		}
		m := unitUserName.FindSubmatch(raw)
		if m == nil {
			continue // a unit without UserName runs as root, never as uid
		}
		u, err := lookup(strings.TrimSpace(string(m[1])))
		if err != nil {
			return false, fmt.Errorf("unit %s: %w", name, err)
		}
		if u == uid {
			n++
		}
	}
	return n <= 1, nil
}

func lookupUID(name string) (int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(u.Uid)
}

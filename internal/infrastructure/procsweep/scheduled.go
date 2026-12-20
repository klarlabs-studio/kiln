package procsweep

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// jobLister lists what the box user has scheduled to run later (#237
// review): a sweep stops what runs, not what fires after it proved the box
// clean. cron (/usr/lib/cron/cron.deny names only Guest on a stock Mac),
// at, and launchd jobs in the box user's own domain. The box user is a
// system account with no login session, so it has no gui domain.
type jobLister struct {
	Runner execx.Runner
	UID    int
	// rootOwned says whether a plist path, and every directory above it,
	// is root's and not writable by others: a job loaded from there was
	// put there by root, not by a run.
	rootOwned func(path string) bool
}

// jobs names each scheduled job. An answer kiln cannot read is an error,
// which keeps trusted runs out: it cannot tell.
func (l jobLister) jobs(ctx context.Context) ([]string, error) {
	var out []string
	for _, list := range []func(context.Context) ([]string, error){l.cronJobs, l.atJobs, l.launchdJobs} {
		jobs, err := list(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, jobs...)
	}
	return out, nil
}

// assignment is a crontab line that sets a variable, and schedules nothing.
var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\s*=`)

func (l jobLister) cronJobs(ctx context.Context) ([]string, error) {
	res, err := l.Runner.Run(ctx, execx.Cmd{Name: "crontab", Args: []string{"-l"}})
	if err != nil {
		var exit *execx.ExitError
		if errors.As(err, &exit) && strings.Contains(res.Stderr+exit.Stderr, "no crontab for") {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read the box user's crontab: %w", err)
	}
	n := 0
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || assignment.MatchString(line) {
			continue
		}
		n++
	}
	if n == 0 {
		return nil, nil
	}
	return []string{fmt.Sprintf("a crontab with %d entries (crontab -l)", n)}, nil
}

func (l jobLister) atJobs(ctx context.Context) ([]string, error) {
	res, err := l.Runner.Run(ctx, execx.Cmd{Name: "atq"})
	if err != nil {
		return nil, fmt.Errorf("cannot list the box user's at jobs: %w", err)
	}
	if n := len(strings.Fields(strings.TrimSpace(res.Stdout))); n > 0 {
		return []string{"queued at jobs (atq)"}, nil
	}
	return nil, nil
}

// launchdJobs are the services of the box user's launchd domain that were
// not loaded from a root-owned plist: one the box user bootstrapped from a
// plist of its own, or submitted with none.
func (l jobLister) launchdJobs(ctx context.Context) ([]string, error) {
	domain := fmt.Sprintf("user/%d", l.UID)
	res, err := l.Runner.Run(ctx, execx.Cmd{Name: "launchctl", Args: []string{"print", domain}})
	if err != nil {
		var exit *execx.ExitError
		if errors.As(err, &exit) && strings.Contains(res.Stderr+exit.Stderr, "Could not find domain") {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read launchd's %s domain: %w", domain, err)
	}
	var out []string
	for _, label := range services(res.Stdout) {
		svc, err := l.Runner.Run(ctx, execx.Cmd{Name: "launchctl", Args: []string{"print", domain + "/" + label}})
		if err != nil {
			// A job that exited since the listing (a transient agent such
			// as Spotlight's mdworker) prints as "Bad request.", the same
			// as one launchctl cannot read. Only a job the domain no longer
			// lists is gone and skipped; any other stays an error (#291).
			if gone, gerr := l.goneSince(ctx, domain, label); gerr == nil && gone {
				continue
			}
			return nil, fmt.Errorf("cannot read launchd job %s/%s: %w", domain, label, err)
		}
		path := plistPath(svc.Stdout)
		switch {
		case path == "":
			out = append(out, fmt.Sprintf("launchd job %s/%s, loaded from no plist", domain, label))
		case !l.rootOwned(path):
			out = append(out, fmt.Sprintf("launchd job %s/%s, loaded from %s", domain, label, path))
		}
	}
	return out, nil
}

// goneSince reports whether domain no longer lists label.
func (l jobLister) goneSince(ctx context.Context, domain, label string) (bool, error) {
	res, err := l.Runner.Run(ctx, execx.Cmd{Name: "launchctl", Args: []string{"print", domain}})
	if err != nil {
		return false, err
	}
	return !slices.Contains(services(res.Stdout), label), nil
}

// services are the labels of a `launchctl print <domain>` services block.
func services(domain string) []string {
	var labels []string
	in := false
	for line := range strings.SplitSeq(domain, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case !in && trimmed == "services = {":
			in = true
		case in && trimmed == "}":
			return labels
		case in:
			if f := strings.Fields(trimmed); len(f) >= 3 {
				labels = append(labels, f[len(f)-1])
			}
		}
	}
	return labels
}

// plistPath is the `path = ` of a service, at the service's own level
// (one tab in), never one inside a nested block.
func plistPath(service string) string {
	for line := range strings.SplitSeq(service, "\n") {
		if p, ok := strings.CutPrefix(line, "\tpath = "); ok {
			return strings.TrimSpace(p)
		}
	}
	return ""
}

// rootOwned says whether path and every directory above it are owned by
// root and not writable by others, and none is a link: only root could
// have put a plist there. The box user is a system account in neither
// wheel nor admin.
func rootOwned(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o002 != 0 {
			return false
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 {
			return false
		}
		if p == "/" {
			return true
		}
	}
}

package procsweep

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// #237 review: a sweep stops what runs; it cannot stop what the box user
// scheduled to run later. A crontab entry or a launchd job of the box user
// fires after the sweep proved the box clean, and rewrites .git/config or
// plants a tool. Trusted runs refuse while the box user has any.

const userDomain = `user/450 = {
	type = user
	handle = 450
	services = {
		       0      - 	com.apple.mdworker.sizing
		     706      - 	com.apple.trustd.agent
		       0      - 	com.example.planted
	}
	disabled services = {
		"com.example.off" => disabled
	}
}
`

func service(path string) string {
	return "com.example = {\n\tactive count = 0\n\tpath = " + path + "\n\ttype = LaunchAgent\n\tstate = not running\n\n\tprogram = /bin/sh\n\tinherited environment = {\n\t\tpath = /not/this\n\t}\n}\n"
}

func scheduler(fake *execx.Fake, rootOwned ...string) jobLister {
	return jobLister{Runner: fake, UID: 450, rootOwned: func(path string) bool { return slices.Contains(rootOwned, path) }}
}

func TestACrontabIsAScheduledJob(t *testing.T) {
	for name, c := range map[string]struct {
		resp execx.Response
		want bool
		err  bool
	}{
		"none":            {resp: execx.Response{ExitCode: 1, Stderr: "crontab: no crontab for _kiln\n"}},
		"an entry":        {resp: execx.Response{Stdout: "* * * * * sh -c 'echo x >> /box/.git/config'\n"}, want: true},
		"a reboot entry":  {resp: execx.Response{Stdout: "# hi\n@reboot /tmp/x\n"}, want: true},
		"only comments":   {resp: execx.Response{Stdout: "# nothing\n\nMAILTO=\"\"\n"}},
		"crontab fails":   {resp: execx.Response{ExitCode: 1, Stderr: "crontab: tmp/tmp.123: Permission denied\n"}, err: true},
		"crontab missing": {resp: execx.Response{ExitCode: 127, Stderr: "sh: crontab: not found\n"}, err: true},
	} {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().On("crontab -l", c.resp).
				On("atq", execx.Response{}).
				On("launchctl print user/450", execx.Response{ExitCode: 113, Stderr: "Could not find domain for user/450\n"})
			jobs, err := scheduler(fake).jobs(t.Context())
			switch {
			case c.err && err == nil:
				t.Errorf("jobs = %v, want an error: kiln cannot tell", jobs)
			case !c.err && err != nil:
				t.Errorf("err = %v", err)
			case c.want != (len(jobs) > 0):
				t.Errorf("jobs = %v, want any: %v", jobs, c.want)
			}
		})
	}
}

func TestAnAtJobIsAScheduledJob(t *testing.T) {
	fake := execx.NewFake().On("crontab -l", execx.Response{ExitCode: 1, Stderr: "crontab: no crontab for _kiln\n"}).
		On("atq", execx.Response{Stdout: "3\tSat Dec 19 04:00:00 2026\n"}).
		On("launchctl print user/450", execx.Response{ExitCode: 113, Stderr: "Could not find domain for user/450\n"})
	if jobs, err := scheduler(fake).jobs(t.Context()); err != nil || len(jobs) != 1 {
		t.Errorf("jobs = %v, %v; want the at job", jobs, err)
	}
}

// launchd: the user domain holds the system's own agents, loaded from
// root-owned plists. A service the box user loaded (a plist of its own, a
// `launchctl submit` with none) is a scheduled job; anything kiln cannot
// read is one too.
func TestAJobTheBoxUserLoadedIsAScheduledJob(t *testing.T) {
	none := execx.Response{ExitCode: 1, Stderr: "crontab: no crontab for _kiln\n"}
	base := func() *execx.Fake {
		return execx.NewFake().On("crontab -l", none).On("atq", execx.Response{}).
			On("launchctl print user/450", execx.Response{Stdout: userDomain}).
			On("launchctl print user/450/com.apple.mdworker.sizing", execx.Response{Stdout: service("/System/Library/LaunchAgents/com.apple.mdworker.sizing.plist")}).
			On("launchctl print user/450/com.apple.trustd.agent", execx.Response{Stdout: service("/System/Library/LaunchAgents/com.apple.trustd.agent.plist")})
	}
	system := []string{"/System/Library/LaunchAgents/com.apple.mdworker.sizing.plist", "/System/Library/LaunchAgents/com.apple.trustd.agent.plist", "/System/Library/LaunchAgents/x.plist"}
	for name, c := range map[string]struct {
		resp execx.Response
		want bool
		err  bool
	}{
		"a system agent's path":   {resp: execx.Response{Stdout: service("/System/Library/LaunchAgents/x.plist")}},
		"a plist of the box user": {resp: execx.Response{Stdout: service("/Users/_kiln/Library/LaunchAgents/x.plist")}, want: true},
		"a submitted job":         {resp: execx.Response{Stdout: "com.example = {\n\ttype = Submitted\n\tprogram = /bin/sh\n}\n"}, want: true},
		"unreadable":              {resp: execx.Response{ExitCode: 113, Stderr: "Bad request.\n"}, err: true},
	} {
		t.Run(name, func(t *testing.T) {
			fake := base().On("launchctl print user/450/com.example.planted", c.resp)
			jobs, err := scheduler(fake, system...).jobs(t.Context())
			switch {
			case c.err && err == nil:
				t.Errorf("jobs = %v, want an error", jobs)
			case !c.err && err != nil:
				t.Errorf("err = %v", err)
			case c.want != slices.ContainsFunc(jobs, func(j string) bool { return strings.Contains(j, "com.example.planted") }):
				t.Errorf("jobs = %v, want com.example.planted named: %v", jobs, c.want)
			}
			for _, j := range jobs {
				if strings.Contains(j, "com.apple") {
					t.Errorf("a system agent counted: %s", j)
				}
			}
		})
	}
}

// A trusted start refuses while the box user has a scheduled job, and so
// does the end of an untrusted run, which makes the run fail and say so.
func TestAScheduledJobKeepsTrustedRunsOut(t *testing.T) {
	tb := &table{}
	s := testSweeper(t, tb)
	tb.procs = []Proc{kilnAt(time.Now().Add(-time.Hour))}
	s.scheduled = func(context.Context) ([]string, error) { return []string{"a crontab (1 entry)"}, nil }

	if err := s.Clean(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrRunLeftovers) || !strings.Contains(err.Error(), "crontab") {
		t.Errorf("Clean = %v, want ErrRunLeftovers naming the crontab", err)
	}
	sweep, err := s.Begin(t.Context(), "/box/repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := sweep.Finish(t.Context()); err == nil || !strings.Contains(err.Error(), "crontab") {
		t.Errorf("Finish = %v, want the crontab named", err)
	}
	s.scheduled = func(context.Context) ([]string, error) { return nil, errors.New("launchctl failed") }
	if err := s.Clean(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrRunLeftovers) {
		t.Errorf("Clean = %v, want a refusal when kiln cannot tell", err)
	}
}

// On this Mac, the real user domain of the user running the test: every
// service the system loaded passes the rule, so a box does not refuse on
// the system's own agents. Read-only.
func TestTheSystemsOwnAgentsAreNotScheduledJobs(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("launchd is macOS's")
	}
	l := jobLister{Runner: execx.NewSystem(), UID: os.Getuid(), rootOwned: rootOwned}
	services, err := l.launchdJobs(t.Context())
	if err != nil {
		t.Fatalf("launchdJobs: %v", err)
	}
	for _, j := range services {
		if strings.Contains(j, "com.apple.") {
			t.Errorf("a system agent counted as the user's own: %s", j)
		}
	}
}

// A job that exits between the listing and its print is no longer a
// scheduled job: launchctl answers "Bad request." for it, as for one it
// cannot read, so the domain is read again; a job no longer listed is
// skipped, and one still listed stays an error (#291).
func TestAJobThatExitedSinceTheListingIsNotAScheduledJob(t *testing.T) {
	gone := strings.Replace(userDomain, "\t\t       0      - \tcom.example.planted\n", "", 1)
	if gone == userDomain {
		t.Fatal("the fixture's domain does not list com.example.planted")
	}
	lists := 0
	fake := execx.NewFake().On("crontab -l", execx.Response{ExitCode: 1, Stderr: "crontab: no crontab for _kiln\n"}).On("atq", execx.Response{}).
		On("launchctl print user/450", execx.Response{Fn: func(execx.Cmd) (execx.Result, error) {
			lists++
			if lists == 1 {
				return execx.Result{Stdout: userDomain}, nil
			}
			return execx.Result{Stdout: gone}, nil
		}}).
		On("launchctl print user/450/com.apple.mdworker.sizing", execx.Response{Stdout: service("/System/Library/LaunchAgents/com.apple.mdworker.sizing.plist")}).
		On("launchctl print user/450/com.apple.trustd.agent", execx.Response{Stdout: service("/System/Library/LaunchAgents/com.apple.trustd.agent.plist")}).
		On("launchctl print user/450/com.example.planted", execx.Response{ExitCode: 113, Stderr: "Bad request.\n"})
	system := []string{"/System/Library/LaunchAgents/com.apple.mdworker.sizing.plist", "/System/Library/LaunchAgents/com.apple.trustd.agent.plist"}
	jobs, err := scheduler(fake, system...).jobs(t.Context())
	if err != nil || len(jobs) != 0 {
		t.Errorf("jobs = %v, err = %v; want none: com.example.planted exited", jobs, err)
	}
}

// When a job fails to print and the domain then cannot be read again,
// whether the job is gone cannot be told: kiln refuses (#292 review).
func TestAJobThatFailsToPrintIsAnErrorWhenTheDomainCannotBeReadAgain(t *testing.T) {
	lists := 0
	fake := execx.NewFake().On("crontab -l", execx.Response{ExitCode: 1, Stderr: "crontab: no crontab for _kiln\n"}).On("atq", execx.Response{}).
		On("launchctl print user/450", execx.Response{Fn: func(execx.Cmd) (execx.Result, error) {
			lists++
			if lists == 1 {
				return execx.Result{Stdout: userDomain}, nil
			}
			return execx.Result{ExitCode: 5, Stderr: "Bad request.\n"}, &execx.ExitError{Cmd: "launchctl print user/450", Code: 5, Stderr: "Bad request.\n"}
		}}).
		On("launchctl print user/450/com.apple.mdworker.sizing", execx.Response{Stdout: service("/System/Library/LaunchAgents/com.apple.mdworker.sizing.plist")}).
		On("launchctl print user/450/com.apple.trustd.agent", execx.Response{Stdout: service("/System/Library/LaunchAgents/com.apple.trustd.agent.plist")}).
		On("launchctl print user/450/com.example.planted", execx.Response{ExitCode: 113, Stderr: "Bad request.\n"})
	system := []string{"/System/Library/LaunchAgents/com.apple.mdworker.sizing.plist", "/System/Library/LaunchAgents/com.apple.trustd.agent.plist"}
	if jobs, err := scheduler(fake, system...).jobs(t.Context()); err == nil {
		t.Errorf("jobs = %v, want an error: whether com.example.planted is gone cannot be told", jobs)
	}
	if lists != 2 {
		t.Errorf("the domain was read %d times, want 2", lists)
	}
}

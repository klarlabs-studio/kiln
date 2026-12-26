// Package task runs the automation that is neither a check nor an artifact.
//
// A pipeline does three kinds of thing. It decides whether a commit is good —
// that is warden's, and `.warden.yaml` is the only language kiln speaks for
// it. It produces signed artifacts — that is `publish:`, and everything about
// it is shaped by the need to keep the provenance claim honest. And then there
// is the rest: uploading a scan result, opening a remediation pull request,
// refreshing a docs site. Work that has to happen on a commit and produces
// nothing anyone will verify later.
//
// That third category is what this package is for, and it is deliberately the
// weakest of the three. A task cannot mint provenance, cannot add to what a
// run publishes, and cannot make an unsigned thing look signed. Its blast
// radius is a check that goes red and whatever the command itself did.
package task

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/freshcache"
	"go.klarlabs.de/kiln/internal/infrastructure/gocache"
)

// OK reports whether the task passed, or failed in a way the pipeline accepts.
// Runner executes tasks.
type Runner struct {
	Exec execx.Runner
	// Shell is the interpreter. `sh` rather than `bash`, because a task that
	// runs on the build box should not depend on which box.
	Shell string
	// GoCache is the kiln-owned Go build cache a task's children use, or
	// empty to leave GOCACHE as the environment has it. A task that runs
	// `go build` writes as much cache as the gate does. See package gocache.
	GoCache string
	// FreshDir is where a task with secrets makes its own empty caches
	// (isolation.Policy.FreshCaches, #339); empty is the system's temporary
	// directory, where worktree.Reap collects a set a killed run left.
	FreshDir string
}

// New builds a runner.
func New(r execx.Runner) *Runner { return &Runner{Exec: r, Shell: "sh"} }

// Run executes one task and returns what happened.
//
// The command runs under `sh -euc`: -e so a script that fails halfway fails,
// rather than reporting success because its last line happened to be an echo,
// and -u so a typo'd variable is an error instead of an empty string quietly
// deleting the wrong directory.
func (t *Runner) Run(ctx context.Context, req ports.TaskRequest) ports.TaskResult {
	started := time.Now()

	dir := req.Dir
	if req.Task.Workdir != "" {
		dir = filepath.Join(req.Dir, req.Task.Workdir)
	}

	shell := t.Shell
	if shell == "" {
		shell = "sh"
	}

	// The command is repository-authored, so a fork pull request that could
	// read the operator's environment would make every secret on the box a
	// matter of opening a pull request. The gate already runs this way; a task
	// is no more trustworthy than the gate.
	environ := os.Environ()
	if !req.Policy.Secrets {
		environ = execx.ScrubbedEnviron()
	}
	// A path, not a credential: a fork task gets it too.
	cache := t.GoCache
	if !req.Policy.Secrets {
		// A task without secrets writes its own cache, never the trusted
		// one signed builds read (#142).
		cache = gocache.UntrustedDir(cache)
	}
	environ = gocache.Env(environ, cache)
	// A task with secrets builds with caches of its own, removed when it
	// ends, failed or cancelled too, never the box's a run without secrets
	// could have written (#339). One it cannot have stops it.
	if req.Policy.FreshCaches() {
		set, err := freshcache.ForRun(t.FreshDir)
		if err != nil {
			return ports.TaskResult{Name: req.Name, Duration: time.Since(started),
				Err: fmt.Errorf("task %s: its own caches, so it did not run: %w", req.Name, err)}
		}
		// Not removed means left for worktree.Reap, not the task's failure.
		defer func() { _ = set.Close() }()
		environ = set.Env(environ)
	}

	cmd := execx.Cmd{
		Name:   shell,
		Args:   []string{"-euc", req.Task.Run},
		Dir:    dir,
		Env:    append(append(environ, req.ServiceEnv...), t.env(req)...),
		Stdout: req.Output,
		Stderr: req.Output,
	}
	if req.Policy.Confined() {
		// The worktree, not the workdir: a task may read its siblings. The
		// untrusted cache is the only other path it may write (#66 split 7).
		cmd.Confine = &execx.Confinement{Root: req.Dir, GitCommon: req.Git.Common, GitPrivate: req.Git.Private}
		if cache != "" {
			cmd.Confine.Writable = []string{cache}
		}
	}

	_, err := t.Exec.Run(ctx, cmd)

	result := ports.TaskResult{Name: req.Name, Duration: time.Since(started)}
	if missing, ok := t.predates(ctx, req.Dir, dir, req.Task.Run, err); ok {
		result.Err = &ports.NotApplicableError{Task: req.Name, Path: missing}
		return result
	}
	if err != nil {
		result.Err = fmt.Errorf("%w: %s: %w", ports.ErrTaskFailed, req.Name, err)
		result.Tolerated = req.Task.AllowFailure
	}
	return result
}

// env exports what a task needs to know about the run it belongs to.
//
// Named KILN_ rather than GITHUB_ on purpose. A task that reads GITHUB_SHA
// would keep working when somebody moved it back into Actions and silently
// mean something subtly different — the merge commit rather than the head.
func (t *Runner) env(req ports.TaskRequest) []string {
	return []string{
		"KILN_SHA=" + req.SHA,
		"KILN_REF=" + req.Ref,
		"KILN_EVENT=" + req.Event,
		"KILN_TASK=" + req.Name,
	}
}

// humanInterval prints a duration the way an operator wrote it. Go renders 24h
// as "24h0m0s", which is correct and reads like a bug in the config file.
func humanInterval(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return d.String()
	}
}

// Describe renders a task's routing for `kiln doctor`.
func Describe(name string, t config.Task) string {
	events := strings.Join(t.On, ", ")
	if t.Every.Std() > 0 {
		events += " every " + humanInterval(t.Every.Std())
	}
	line := fmt.Sprintf("%s on %s", name, events)
	if pr := t.PullRequest; pr != nil {
		line += fmt.Sprintf(" → pull request on %s", pr.Branch)
	}
	if t.AllowFailure {
		line += " (failure tolerated)"
	}
	return line
}

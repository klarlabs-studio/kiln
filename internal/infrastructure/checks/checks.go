// Package checks reports Kiln's phases to GitHub Checks.
//
// Humans already have a UI: the pull request page. Kiln does not build a
// dashboard; it posts two check runs and lets GitHub render them.
//
// The two names below are a contract, not labels. Branch protection rules
// require checks *by name*, and RollOps' PR writeback waits on them. Renaming
// one silently unblocks every protected branch that was waiting for it, so a
// change here needs a migration note, not just a commit.
package checks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"

	"go.klarlabs.de/kiln/internal/application/ports"

	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// The check-run names Kiln posts. Do not rename without a migration note.

// GitHub is the real reporter.
type GitHub struct {
	Client *github.Client
	Log    ports.Logger

	// runs maps name+sha to the check-run id opened by Start, so Complete can
	// close the right one. It is per-process: a `kiln run` that crashes leaves
	// an in-progress check behind, which is the honest state — nothing
	// concluded, because nothing finished.
	mu   sync.Mutex
	runs map[string]int64
	// statuses records that the Checks API refused this token, so the rest of
	// the process posts commit statuses without asking again.
	statuses bool
}

// statusesOnly reports whether this process has already learned that the token
// cannot create check runs.
func (g *GitHub) statusesOnly() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.statuses
}

func (g *GitHub) useStatuses() {
	g.mu.Lock()
	g.statuses = true
	g.mu.Unlock()
}

// statusState maps a check conclusion onto the four a commit status has.
//
// ports.ConclusionNeutral and skipped become success rather than failure: both mean "this did
// not go wrong", and a required context that reads failure would block a merge
// for something the pipeline deliberately did not do.
func statusState(c ports.Conclusion) string {
	switch c {
	case ports.ConclusionFailure:
		return "failure"
	default:
		return "success"
	}
}

// NewGitHub builds a reporter.
func NewGitHub(c *github.Client, log ports.Logger) *GitHub {
	if log == nil {
		log = obs.Discard()
	}
	return &GitHub{Client: c, Log: log, runs: map[string]int64{}}
}

func (g *GitHub) Start(ctx context.Context, name, sha string) error {
	if !g.Client.Enabled() {
		return nil
	}
	if g.statusesOnly() {
		return g.Client.CreateStatus(ctx, sha, "pending", name, "running")
	}

	run, err := g.Client.CreateCheckRun(ctx, name, sha)
	if errors.Is(err, github.ErrNeedsGitHubApp) {
		// The Checks API only accepts a GitHub App. A personal access token
		// gets one 403 and then this reporter switches to commit statuses for
		// the rest of the process — branch protection accepts either as a
		// required context, so the name still gates a merge.
		g.useStatuses()
		g.Log.Info("posting commit statuses instead of check runs",
			"why", "the checks api requires a github app; this token is not one")
		return g.Client.CreateStatus(ctx, sha, "pending", name, "running")
	}
	if err != nil {
		return fmt.Errorf("checks: open %q: %w", name, err)
	}
	g.mu.Lock()
	g.runs[key(name, sha)] = run.ID
	g.mu.Unlock()
	g.Log.Debug("check opened", "check", name, "sha", sha, "id", int(run.ID))
	return nil
}

func (g *GitHub) Complete(ctx context.Context, name, sha string, c ports.Conclusion, title, summary string) error {
	if !g.Client.Enabled() {
		return nil
	}

	if g.statusesOnly() {
		return g.Client.CreateStatus(ctx, sha, statusState(c), name, title)
	}

	g.mu.Lock()
	id, ok := g.runs[key(name, sha)]
	g.mu.Unlock()

	if !ok {
		// Start failed or was never called — a transient API error at the
		// beginning of the run. Opening a check just to conclude it is better
		// than losing the verdict entirely.
		created, err := g.Client.CreateCheckRun(ctx, name, sha)
		if errors.Is(err, github.ErrNeedsGitHubApp) {
			g.useStatuses()
			return g.Client.CreateStatus(ctx, sha, statusState(c), name, title)
		}
		if err != nil {
			return fmt.Errorf("checks: reopen %q to conclude it: %w", name, err)
		}
		id = created.ID
	}

	if err := g.Client.CompleteCheckRun(ctx, id, string(c), title, summary); err != nil {
		return fmt.Errorf("checks: conclude %q: %w", name, err)
	}
	g.Log.Debug("check completed", "check", name, "sha", sha, "conclusion", string(c))
	return nil
}

// WaitOn keeps the held check in progress and says what it waits for, or
// opens one when none is held, and returns its id. A held id is used only
// once read back as this commit's open check of that name; any other opens
// a check of its own. With commit statuses, the status stays pending with
// title as its description.
func (g *GitHub) WaitOn(ctx context.Context, name, sha, held, title, summary string) (string, error) {
	if !g.Client.Enabled() {
		return "", nil
	}
	if g.statusesOnly() {
		return "", g.Client.CreateStatus(ctx, sha, "pending", name, title)
	}
	id, open, err := g.heldOpen(ctx, name, sha, held)
	if err != nil {
		// Unread, the check is still the commit's: kept, for the next tick.
		return held, fmt.Errorf("checks: read the held %q: %w", name, err)
	}
	if !open {
		created, err := g.Client.CreateCheckRun(ctx, name, sha)
		if errors.Is(err, github.ErrNeedsGitHubApp) {
			g.useStatuses()
			return "", g.Client.CreateStatus(ctx, sha, "pending", name, title)
		}
		if err != nil {
			return "", fmt.Errorf("checks: open %q: %w", name, err)
		}
		id = created.ID
	}
	opened := strconv.FormatInt(id, 10)
	if err := g.Client.WaitCheckRun(ctx, id, title, summary); err != nil {
		return opened, fmt.Errorf("checks: say what %q waits for: %w", name, err)
	}
	return opened, nil
}

// ConcludeOn concludes the held check once read back as this commit's open
// check of that name; otherwise, a held id unread included, it concludes a
// check of its own, which the forge shows as the commit's latest.
func (g *GitHub) ConcludeOn(ctx context.Context, name, sha, held string, c ports.Conclusion, title, summary string) error {
	if !g.Client.Enabled() || g.statusesOnly() {
		return g.Complete(ctx, name, sha, c, title, summary)
	}
	id, open, err := g.heldOpen(ctx, name, sha, held)
	if err != nil || !open {
		created, err := g.Client.CreateCheckRun(ctx, name, sha)
		if errors.Is(err, github.ErrNeedsGitHubApp) {
			g.useStatuses()
			return g.Complete(ctx, name, sha, c, title, summary)
		}
		if err != nil {
			return fmt.Errorf("checks: open %q to conclude it: %w", name, err)
		}
		id = created.ID
	}
	if err := g.Client.CompleteCheckRun(ctx, id, string(c), title, summary); err != nil {
		return fmt.Errorf("checks: conclude %q: %w", name, err)
	}
	g.Log.Debug("check completed", "check", name, "sha", sha, "conclusion", string(c))
	return nil
}

// heldOpen reads the held check back: open is true only for an in-progress
// check of that name on that commit. No id held is no error.
func (g *GitHub) heldOpen(ctx context.Context, name, sha, held string) (int64, bool, error) {
	id, err := strconv.ParseInt(held, 10, 64)
	if err != nil || id <= 0 {
		return 0, false, nil
	}
	run, err := g.Client.GetCheckRun(ctx, id)
	var apiErr *github.APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		// Gone: no open check.
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, run.Name == name && run.HeadSHA == sha && run.Status != "completed", nil
}

func key(name, sha string) string { return name + "@" + sha }

// Recording captures calls in memory, for tests and for `--dry-run`.
type Recording struct {
	mu     sync.Mutex
	Events []Event
	opened int
}

// Event is one recorded call.
type Event struct {
	Name    string
	SHA     string
	Started bool
	// Waiting is a check kept in progress, saying what it waits for.
	Waiting    bool
	Conclusion ports.Conclusion
	Title      string
	Summary    string
	// Held is the check a wait or a verdict was said on, by id: "" for a
	// check that was opened for it.
	Held string
}

func (r *Recording) Start(_ context.Context, name, sha string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Events = append(r.Events, Event{Name: name, SHA: sha, Started: true})
	return nil
}

func (r *Recording) Complete(_ context.Context, name, sha string, c ports.Conclusion, title, summary string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Events = append(r.Events, Event{
		Name: name, SHA: sha, Conclusion: c, Title: title, Summary: summary,
	})
	return nil
}

// Wait records a check kept in progress, with what it waits for.
// WaitOn records a check kept in progress, with what it waits for, on the
// held check, or on one it opens: "check-N", by how many it opened.
func (r *Recording) WaitOn(_ context.Context, name, sha, held, title, summary string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Events = append(r.Events, Event{Name: name, SHA: sha, Waiting: true, Title: title, Summary: summary, Held: held})
	if held != "" {
		return held, nil
	}
	r.opened++
	return "check-" + strconv.Itoa(r.opened), nil
}

// ConcludeOn records a verdict, on the held check or a new one.
func (r *Recording) ConcludeOn(_ context.Context, name, sha, held string, c ports.Conclusion, title, summary string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Events = append(r.Events, Event{Name: name, SHA: sha, Conclusion: c, Title: title, Summary: summary, Held: held})
	return nil
}

// WaitingTitle is what the check last said it waits for, while no verdict
// came after it.
func (r *Recording) WaitingTitle(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.Events) - 1; i >= 0; i-- {
		e := r.Events[i]
		switch {
		case e.Name != name || e.Started:
		case e.Waiting:
			return e.Title
		default:
			return ""
		}
	}
	return ""
}

// Conclusions returns the verdict recorded for a check, and whether one was.
func (r *Recording) Conclusions(name string) (ports.Conclusion, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.Events) - 1; i >= 0; i-- {
		if r.Events[i].Name == name && !r.Events[i].Started && !r.Events[i].Waiting {
			return r.Events[i].Conclusion, true
		}
	}
	return "", false
}

// Started reports whether a check was opened.
func (r *Recording) Started(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.Events {
		if e.Name == name && e.Started {
			return true
		}
	}
	return false
}

// Summary returns the summary body recorded for a check.
func (r *Recording) Summary(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.Events) - 1; i >= 0; i-- {
		if r.Events[i].Name == name && !r.Events[i].Started && !r.Events[i].Waiting {
			return r.Events[i].Summary
		}
	}
	return ""
}

// Failing wraps a ports.Reporter and returns an error from every call, so a test can
// assert that reporting trouble does not change a run's verdict.
type Failing struct{ Err error }

func (f Failing) Start(context.Context, string, string) error { return f.err() }
func (f Failing) Complete(context.Context, string, string, ports.Conclusion, string, string) error {
	return f.err()
}
func (f Failing) err() error {
	if f.Err != nil {
		return f.Err
	}
	return errors.New("checks unavailable")
}

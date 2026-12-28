package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/watch"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
	"go.klarlabs.de/kiln/internal/infrastructure/task"
)

// runStatus reads the ledger. It never runs anything, so it is safe on a busy
// box, and it works with no credentials at all.
func runStatus(ctx context.Context, args []string, io IO) error {
	fs := newFlagSet("status", io)
	dir := fs.String("dir", "", "repository directory")
	asJSON := fs.Bool("json", false, "emit the run as JSON")
	list := fs.Int("list", 0, "show the N most recent runs instead of one")
	box := fs.String("box", "", "read an installed box's ledger: its name, or auto for the box "+
		"watching this repository (kiln box list); with --stats, all for every box and the machine")
	stats := fs.Bool("stats", false, "summarise the ledger over --window: results, verified per hour, "+
		"p50/p90 from discovery to a verified result, runner minutes per result, retries")
	window := fs.Duration("window", 24*time.Hour, "the window --stats summarises, ending now")
	steps := fs.Bool("steps", false, "with --stats, warden's per-step timing: p50/p90 per step, how often it "+
		"did not execute, and how many of the runs failed; untrusted runs apart")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}
	if *steps && !*stats {
		return failWith(ExitUsage, "--steps is a part of --stats: use kiln status --stats --steps")
	}
	if *stats {
		return runStats(ctx, io, *dir, *box, statsOptions{window: *window, asJSON: *asJSON, steps: *steps})
	}

	ledger, repoDir, err := ledgerFor(ctx, *dir, *box)
	if err != nil {
		return err
	}
	if !*asJSON {
		printWaitingTags(io, repoDir)
		printWaitingReruns(io, repoDir)
	}

	if *list > 0 {
		return printList(io, ledger, *list, *asJSON)
	}

	r, err := lookup(ledger, fs.Arg(0))
	if err != nil {
		return err
	}
	kept := keptFiles(r, filepath.Dir(ledger.Path()))
	if *asJSON {
		// The run record, plus what each task kept: the same as the text.
		return writeJSON(io, struct {
			*run.Run
			Kept map[string][]string `json:"kept,omitempty"`
		}{r, kept})
	}
	printStatus(io, r)
	printTasks(io, r, kept)
	return nil
}

// ledgerFor is the ledger status reads: the repository's own, or with box
// set, the ledger of an installed box. A box's ledger is opened as a file
// and nothing else of the box is loaded: not its pipeline, not its
// environment, not its credentials.
func ledgerFor(ctx context.Context, dir, box string) (*store.File, string, error) {
	if box != "" {
		served, err := boxDir(dir)
		if err != nil {
			return nil, "", wrapExit(ExitConfig, err)
		}
		b, err := selectBox(ctx, box, served)
		if err != nil {
			return nil, "", err
		}
		return store.NewFile(b.Ledger), b.Dir, nil
	}
	deps, err := boot.Build(ctx, boot.Options{Dir: dir})
	if err != nil {
		return nil, "", wrapExit(ExitConfig, err)
	}
	return deps.Store, deps.Dir, nil
}

// printWaitingTags says which tags wait on a box that does not build tags
// (#373), as its last tick found them, with the command that builds each.
func printWaitingTags(io IO, dir string) {
	w, ok := watch.ReadWaitingTags(dir)
	if !ok {
		return
	}
	for _, t := range w.Tags {
		io.printf("tag     %s is not built: this box does not build tags (watch.tags: false); "+
			"build it with: %s\n", strings.TrimPrefix(t.Name, "refs/tags/"), t.Command())
	}
}

// printWaitingReruns says which red pull request heads the box holds until
// no other build waits for the machine (#412), as its last tick found them.
func printWaitingReruns(io IO, dir string) {
	w, ok := watch.ReadWaitingReruns(dir)
	if !ok {
		return
	}
	for _, r := range w.Reruns {
		io.printf("waits   %s %s: red, unchanged; runs again once no other build waits for the machine "+
			"(kiln retry %s runs it now)\n", r.Ref, run.ShortSHA(r.SHA), run.ShortSHA(r.SHA))
	}
}

func lookup(ledger *store.File, id string) (*run.Run, error) {
	var (
		r   *run.Run
		err error
	)
	if id == "" {
		r, err = ledger.Latest()
	} else {
		r, err = ledger.Get(id)
	}

	if errors.Is(err, store.ErrNotFound) {
		if id == "" {
			// An empty ledger is not an error. A fresh checkout has simply not
			// built anything yet, and saying so beats a stack of jargon.
			return nil, failWith(ExitError, "no runs recorded in %s yet", ledger.Path())
		}
		return nil, failWith(ExitError, "no run %q in %s", id, ledger.Path())
	}
	if err != nil {
		return nil, wrapExit(ExitError, err)
	}
	return r, nil
}

func printList(io IO, ledger *store.File, limit int, asJSON bool) error {
	runs, err := ledger.List()
	if err != nil {
		return wrapExit(ExitError, err)
	}
	if len(runs) > limit {
		runs = runs[:limit]
	}
	if asJSON {
		return writeJSON(io, runs)
	}
	if len(runs) == 0 {
		io.printf("no runs recorded in %s yet\n", ledger.Path())
		return nil
	}

	for _, r := range runs {
		phase := phaseLabel(r)
		if r.Phase == run.PhaseFailed && r.Cause != "" && r.Cause != run.CauseAwaitingStatement {
			phase += " (" + string(r.Cause) + ")"
		}
		if r.GateStatus != "" && r.GateStatus != run.GateStatusSuccess {
			phase += " (status " + string(r.GateStatus) + ")"
		}
		io.printf("%-10s %-9s %-20s %-24s %s\n",
			run.ShortSHA(r.SHA), r.Event, phase, truncateRef(r.Ref), r.StartedAt.Format(time.RFC3339))
	}
	return nil
}

func printStatus(io IO, r *run.Run) {
	io.printf("run     %s\n", r.ID)
	io.printf("commit  %s\n", r.SHA)
	if r.Ref != "" {
		io.printf("ref     %s\n", r.Ref)
	}
	if r.Repo != "" {
		io.printf("repo    %s\n", r.Repo)
	}
	io.printf("event   %s", r.Event)
	if r.Fork {
		io.print(" (fork)")
	}
	io.printf("\nphase   %s\n", phaseLabel(r))
	if r.Phase == run.PhaseFailed {
		io.printf("cause   %s\n", causeLabel(r))
	}
	if r.GateStatus != "" {
		io.printf("status  warden's commit status on the forge: %s\n", gateStatusLabel(r.GateStatus))
	}

	switch {
	case r.ProvenBy != "":
		io.printf("prove   satisfied by the trusted proof of %s (identical tree; no gate ran)\n", run.ShortSHA(r.ProvenBy))
	case r.Skipped:
		io.print("prove   satisfied by a trusted warden note\n")
	}
	printReattested(io, r)
	if r.Digest != "" {
		io.printf("digest  %s\n", r.Digest)
	}
	for _, tag := range r.Tags {
		io.printf("tag     %s\n", tag)
	}
	if r.Error != "" {
		io.printf("error   %s\n", r.Error)
	}
	if r.Timing != nil && r.Timing.PeakRSS > 0 {
		whose := "the gate's largest process"
		if r.Timing.PeakRSSUntrusted {
			whose += "; a run without secrets"
		}
		io.printf("memory  peak %s (%s)\n", sizeOf(r.Timing.PeakRSS), whose)
	}
	if r.Load != nil {
		whose := "other work on the machine"
		if r.Load.GateDriven {
			whose = "the gate's own parallelism"
		}
		// Zero is a share that could not be read: a gate that ran at all
		// used some CPU.
		share := "unknown"
		if r.Load.GateShare > 0 {
			share = fmt.Sprintf("%.0f%%", 100*r.Load.GateShare)
		}
		io.printf("load    %.1f per core at the gate's start, peaked at %.1f; the gate's share of the CPU %s (%s)\n",
			r.Load.Start, r.Load.Peak, share, whose)
	}
	io.printf("started %s\n", r.StartedAt.Format(time.RFC3339))
	if !r.FinishedAt.IsZero() {
		io.printf("took    %s\n", r.Duration().Round(time.Millisecond))
	}
}

// gateStatusLabel is what the forge showed for warden's commit status
// after the run's gate (#343), and that it changed nothing.
func gateStatusLabel(s run.GateStatus) string {
	const recorded = " (recorded; it does not change the run's verdict)"
	switch s {
	case run.GateStatusSuccess:
		return string(s)
	case run.GateStatusPending:
		return "pending, as warden posts it for a partial gate" + recorded
	case run.GateStatusUnknown:
		return "unknown, kiln could not read it" + recorded
	default:
		return string(s) + recorded
	}
}

// causeLabel says whose failure r was, and so how the watch loop retries it
// (#194). The times and limits are engine.Decide's own constants, so the
// text cannot drift from the code.
func causeLabel(r *run.Run) string {
	backoff := "the box's backoff, " + span(engine.RetryBase) + " doubling to " + span(engine.RetryCap)
	switch r.Cause {
	case run.CauseCommit:
		return "the commit's: the gate or a task rejected it; retried when the inputs (kiln, its tools, " +
			"the pipeline) change, else after " + span(engine.SettledRetry)
	case run.CauseEnvironment:
		return fmt.Sprintf("the box's (the host, the machine's load, a missing tool): retried on %s; "+
			"after %d in a row, every %s; after %d in a row whose load the gate drove itself, "+
			"not retried until the inputs change or %s passes",
			backoff, engine.EnvironmentRetryLimit, span(engine.SettledRetry),
			engine.SelfOversubscribedLimit, span(engine.SettledRetry))
	case run.CauseProvenance:
		if r.RepublishRefused != "" {
			return "publication only: the gate passed and its proof was not published; republishing it was " +
				"refused, so the gate runs again on " + backoff
		}
		return "publication only: the gate passed and its proof was not published; republished without a " +
			"gate when the box's note is a trusted proof under the same inputs, else the gate runs again on " +
			backoff
	case run.CauseSuperseded:
		return "superseded: its pull request head moved on; nothing was learnt about the commit"
	case run.CauseStatement:
		return "the commit's statement: it did not count, or none arrived within KILN_STATEMENT_WAIT; " +
			"judged again at the first tick after the remote's note for the commit changes"
	case run.CauseAwaitingStatement:
		return "not the commit's: its delivered statement has not arrived (waiting since " + r.AwaitingSince +
			"); asked again at every tick, until KILN_STATEMENT_WAIT from the first attempt (default " +
			span(engine.DefaultStatementWait) + ")"
	default:
		return "not recorded (a run from before kiln recorded causes): retried on " + backoff
	}
}

// span writes d as a whole number of hours or minutes when it is one.
func span(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	case d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	default:
		return d.String()
	}
}

// printTasks shows what each task did, and the files it kept: the worktree
// is gone by the time anyone asks, and the kept copy is the only one.
func printTasks(io IO, r *run.Run, kept map[string][]string) {
	for _, t := range r.Tasks {
		io.printf("task    %s %s\n", t.Name, taskLabel(t))
		for _, path := range kept[t.Name] {
			io.printf("  kept  %s\n", path)
		}
	}
}

// keptFiles lists, per task, the files it kept for this run under keepRoot
// (.kiln/runs/<run>/<task>/). One reading for the text, the JSON and MCP.
func keptFiles(r *run.Run, keepRoot string) map[string][]string {
	out := map[string][]string{}
	for _, t := range r.Tasks {
		dir := task.KeepDir(keepRoot, r.ID, t.Name)
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				out[t.Name] = append(out[t.Name], path)
			}
			return nil
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func taskLabel(t run.Task) string {
	switch {
	case t.OK:
		return "passed"
	case t.NotApplicable:
		return "not applicable"
	case t.Tolerated:
		return "failed (tolerated)"
	default:
		return "failed"
	}
}

// phaseLabel marks a non-terminal run that has been open too long.
//
// `kiln run` is a one-shot process, so a run still in `proving` hours later
// means the process died — not that a build is taking a long time. Showing it
// as merely "proving" would leave an operator waiting for something that will
// never finish.
func phaseLabel(r *run.Run) string {
	if r.Phase == run.PhaseFailed && r.Cause == run.CauseAwaitingStatement {
		// Not red: nothing was said about the commit yet (ADR 0022).
		return "waiting"
	}
	if r.Phase.Terminal() || time.Since(r.StartedAt) < engine.StaleAfter {
		return string(r.Phase)
	}
	return string(r.Phase) + " (abandoned)"
}

func truncateRef(ref string) string {
	const max = 24
	if len(ref) <= max {
		return ref
	}
	return "…" + ref[len(ref)-max+1:]
}

func writeJSON(io IO, v any) error {
	enc := json.NewEncoder(io.Out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return wrapExit(ExitError, err)
	}
	return nil
}

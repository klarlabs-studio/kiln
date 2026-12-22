package cli

import (
	"context"
	"encoding/json"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/toolguard"
)

// toolsReport is `kiln box tools-report`: the tool guard's records, read and
// changed in no way, for the operator deciding what to do about a refusal
// (#179). For each record: which run took it, how far that run was observed,
// each path it refuses, and whether the file that path ran when recorded is
// still there as it was. It says what changed and when, never who: a
// timestamp or a signature does not name an actor. It acknowledges nothing;
// `kiln box ack-tools` does, after a decision.
func toolsReport(ctx context.Context, io IO, dir, box string, all, asJSON bool) error {
	repo, guard, err := toolGuardFor(ctx, "tools-report", dir, box, all)
	if err != nil {
		return err
	}
	reports, err := guard.Report(ctx, repo)
	if err != nil {
		return wrapExit(ExitError, err)
	}
	if asJSON {
		if reports == nil {
			reports = []toolguard.Report{}
		}
		raw, err := json.MarshalIndent(reports, "", "  ")
		if err != nil {
			return wrapExit(ExitError, err)
		}
		io.printf("%s\n", raw)
		return nil
	}
	if len(reports) == 0 {
		io.print("the tool guard holds no records\n")
		return nil
	}
	for _, r := range reports {
		printToolReport(io, r)
	}
	return nil
}

func printToolReport(io IO, r toolguard.Report) {
	run := r.RunID
	if run == "" {
		run = "unknown"
	}
	kind := "a run while it ran"
	if r.Lasting {
		kind = "an untrusted head's run, kept after it"
	}
	io.printf("record %s\n", r.Record)
	switch r.Observation {
	case toolguard.BaselineAccepted, toolguard.LooksAccepted:
		io.printf("  box clone %s: %s, taken %s\n", r.Repo, r.Observation, r.Started.UTC().Format(time.RFC3339))
		io.printf("  (%s)\n", r.Note)
	default:
		io.printf("  box clone %s, taken by %s: run %s, started %s\n", r.Repo, kind, run, r.Started.UTC().Format(time.RFC3339))
		outcome := string(r.Outcome)
		if outcome == "" {
			outcome = "not recorded"
		}
		io.printf("  how the run ended: %s\n", outcome)
		io.printf("  observation: %s (%s)\n", r.Observation, r.Note)
	}
	if len(r.Refused) == 0 {
		io.print("  refuses nothing\n")
	}
	for _, p := range r.Refused {
		io.printf("  refuses %s, changed %s\n", p.Path, p.When)
		switch {
		case p.New:
			io.print("    new since the record: nothing was there when it was taken\n")
		case p.Recorded == "":
			io.print("    the record names no file it ran\n")
		default:
			io.printf("    ran %s when recorded; that file is %s\n", p.Recorded, p.Backing)
		}
		if p.Now != "" {
			io.printf("    runs %s now\n", p.Now)
		}
	}
	for _, u := range r.Updates {
		io.printf("  lets through %s: a vendor update the guard accepts (recorded at the next trusted run's check)\n", u)
	}
	for _, l := range r.Relinks {
		io.printf("  lets through %s: a link re-created pointing at the same, unchanged file\n", l)
	}
}

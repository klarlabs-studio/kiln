package cli

import (
	"context"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/toolguard"
)

// ackTools is `kiln box ack-tools`: the operator's answer to a tool guard
// refusal (#167). A binary appeared or changed on PATH, in a directory the
// box user can write, after an untrusted run started; the operator says it
// is theirs (a brew upgrade, a go install) and trusted runs start again.
//
// It names every path it accepts, so the acknowledgement is a decision made
// on what is there, not a reset made blind. For the whole box fleet after an
// upgrade, --all; otherwise one box, by --box or --dir.
func ackTools(ctx context.Context, io IO, dir, box string, all bool) error {
	repo, guard, err := toolGuardFor(ctx, "ack-tools", dir, box, all)
	if err != nil {
		return err
	}
	printVendorUpdates(io, guard, repo)
	acked, err := guard.Ack(ctx, repo)
	for _, a := range acked {
		io.printf("accepted for %s:\n", a.Repo)
		for _, path := range a.Changed {
			io.printf("  %s\n", path)
		}
	}
	if err != nil {
		return wrapExit(ExitError, err)
	}
	if len(acked) == 0 {
		io.print("nothing to acknowledge\n")
	}
	return nil
}

// toolGuardFor is the tool guard as the boxes configure it, and the records
// a command is about: one box's (--box, or --dir) or, with --all, every
// box's ("").
func toolGuardFor(ctx context.Context, verb, dir, box string, all bool) (string, *toolguard.Guard, error) {
	if all && box != "" {
		return "", nil, failWith(ExitUsage, "%s: --all and --box are exclusive", verb)
	}
	repo := dir
	switch {
	case all:
		repo = ""
	case box != "":
		b, err := selectBox(ctx, box, dir)
		if err != nil {
			return "", nil, err
		}
		repo = b.Dir
	}
	env := envconfig.Load()
	guard := toolguard.New(env.ToolGuardDir, nil)
	teams, err := toolguard.ParseVendorTeams(env.ToolGuardVendorTeams)
	if err != nil {
		return "", nil, wrapExit(ExitConfig, err)
	}
	guard.VendorTeams = teams
	return repo, guard, nil
}

// printVendorUpdates names the vendor updates the tool guard let through
// without an acknowledgement (#224), for one box's records or every box's:
// the path, the file it runs now, team, identifier, version, cdhash and
// when. They stay listed until the record is taken again.
func printVendorUpdates(io IO, guard *toolguard.Guard, repo string) {
	updates, err := guard.Updates(repo)
	if err != nil {
		io.printf("tool guard: cannot read its records: %v\n", err)
		return
	}
	last := ""
	for _, u := range updates {
		if u.Repo != last {
			io.printf("vendor updates the tool guard accepted, recorded for %s (no acknowledgement needed):\n", u.Repo)
			last = u.Repo
		}
		version := ""
		if u.Version != "" {
			version = ", version " + u.Version
		}
		io.printf("  %s -> %s: team %s, identifier %s%s, cdhash %s, at %s\n", u.Path, u.File, u.Team,
			u.Identifier, version, u.CDHash, u.At.Format(time.RFC3339))
	}
}

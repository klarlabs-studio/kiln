package cli

import (
	"context"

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
	if all && box != "" {
		return failWith(ExitUsage, "ack-tools: --all and --box are exclusive")
	}
	repo := dir
	switch {
	case all:
		repo = ""
	case box != "":
		b, err := selectBox(ctx, box, dir)
		if err != nil {
			return err
		}
		repo = b.Dir
	}
	guard := toolguard.New(envconfig.Load().ToolGuardDir, nil)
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

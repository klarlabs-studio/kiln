package cli

import (
	"context"
	"encoding/json"
	"os"
	"slices"

	"golang.org/x/sys/unix"

	"go.klarlabs.de/kiln/internal/infrastructure/updatecheck"
	"go.klarlabs.de/kiln/internal/version"
)

func runVersion(ctx context.Context, args []string, io IO) {
	build := version.Build()
	update := io.releaseStatus(ctx, build.Version)
	// Version has historically ignored extra arguments. Recognize the new
	// form without changing what those existing invocations print.
	if slices.Equal(args, []string{"--json"}) {
		_ = json.NewEncoder(io.Out).Encode(struct {
			version.BuildInfo
			Update updatecheck.Result `json:"update"`
		}{build, update})
		return
	}
	io.print(build.String() + "\n")
	io.printUpdate(update)
}

func (o IO) releaseStatus(ctx context.Context, build string) updatecheck.Result {
	if o.checkUpdate == nil {
		return updatecheck.Result{Status: updatecheck.NotChecked}
	}
	return o.checkUpdate(ctx, build)
}

func (o IO) printUpdate(update updatecheck.Result) {
	if update.Status == updatecheck.Available {
		o.errf("%s is out, you have %s\n", update.Latest, update.Current)
	}
}

func stdioUpdate(ctx context.Context, build string) updatecheck.Result {
	for _, stream := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		if _, err := unix.IoctlGetWinsize(int(stream.Fd()), unix.TIOCGWINSZ); err != nil {
			return updatecheck.Result{Status: updatecheck.NotChecked}
		}
	}
	return updatecheck.Check(ctx, build)
}

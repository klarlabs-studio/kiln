package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/retryreq"
)

// runRetry is `kiln retry`: the operator asks one box to run one commit
// again now (#194, ADR 0018). It writes a request into the box's retry
// directory, which only the operator can write once the box runs as its own
// user. The box acts on it at its next tick, once, through every check: the
// request skips the wait for a retry, and nothing else. No MCP tool runs it.
func runRetry(ctx context.Context, args []string, io IO) error {
	fs := flag.NewFlagSet("retry", flag.ContinueOnError)
	fs.SetOutput(io.Err)
	box := fs.String("box", "", "the box, by name, or auto for the box watching --dir")
	dir := fs.String("dir", ".", "with --box auto: the repository the box watches")
	sha := fs.String("sha", "", "the full commit id to run again")
	reason := fs.String("reason", "", "why, recorded on the run")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}
	if fs.NArg() > 0 || *box == "" || *sha == "" {
		return failWith(ExitUsage, "usage: kiln retry --box NAME|auto --sha FULL-COMMIT-ID [--reason TEXT]")
	}
	b, err := selectBox(ctx, *box, *dir)
	if err != nil {
		return err
	}
	if b.Repository == "" {
		return failWith(ExitConfig, "box %s: its unit names no repository; install it again", b.Name)
	}
	env, err := unitEnvironment(b.Unit)
	if err != nil {
		return wrapExit(ExitConfig, fmt.Errorf("box %s: %w", b.Name, err))
	}
	fallback, err := defaultRetryDir()
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	target, perm, err := retryTarget(b, env, fallback)
	if err != nil {
		return err
	}
	if b.User == "" {
		// The operator's own directory, for a box running as the operator:
		// kiln retry makes it, the box never does.
		if err := os.MkdirAll(target.Path, 0o700); err != nil {
			return wrapExit(ExitError, err)
		}
	}
	if err := target.Check(); err != nil {
		return wrapExit(ExitConfig, fmt.Errorf("%w: box %s would not read it", err, b.Name))
	}
	id, err := target.WriteMode(b.Repository, *sha, *reason, time.Now(), perm)
	if err != nil {
		return wrapExit(ExitUsage, err)
	}
	io.printf("requested: box %s runs %s again at its next tick, through every check (request %s, valid %d days)\n",
		b.Name, *sha, id, int(retryreq.MaxAge/(24*time.Hour)))
	if b.User == "" {
		io.print("note: this box runs as you, so a run of it could write a request too; that only ever moves a retry of a failed commit earlier (ADR 0018)\n")
	}
	return nil
}

// retryTarget is where a request for box b goes, and its mode: the
// directory and owner b's unit names for a box on its own user, readable by
// it; the operator's own directory for a box running as the operator. A box
// on its own user installed before kiln retry reads no requests.
func retryTarget(b boxInfo, unit map[string]string, fallback string) (*retryreq.Dir, os.FileMode, error) {
	me := os.Getuid()
	if b.User == "" {
		return &retryreq.Dir{Path: fallback, UID: me}, 0o600, nil
	}
	path := unit["KILN_RETRY_DIR"]
	if path == "" {
		return nil, 0, failWith(ExitConfig, "box %s runs as %s and was installed before kiln retry, so it reads "+
			"no requests: install it again (kiln box install --user %s)", b.Name, b.User, b.User)
	}
	uid, err := strconv.Atoi(unit["KILN_RETRY_UID"])
	if err != nil {
		return nil, 0, failWith(ExitConfig, "box %s: its unit names KILN_RETRY_DIR without a KILN_RETRY_UID", b.Name)
	}
	if uid != me {
		return nil, 0, failWith(ExitConfig, "box %s takes requests only from uid %d, and you are uid %d", b.Name, uid, me)
	}
	return &retryreq.Dir{Path: path, UID: uid}, 0o644, nil
}

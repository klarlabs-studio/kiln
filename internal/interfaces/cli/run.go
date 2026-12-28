package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/forge"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// runRun builds one commit.
func runRun(ctx context.Context, args []string, io IO) error {
	building := false
	err := runRunPhases(ctx, args, io, &building)
	return stoppedRun(ctx, err, building)
}

// stoppedRun says what a run stopped by its context did, and never lets it
// exit 0 (#399): report reads a cancellation as a clean stop, which is right
// for a watch loop and wrong for a run asked for by name. Before the build
// a stop shows up as whatever its phase made of a killed git (a "not a git
// repository", a lock or queue error), so any error then is the stop's.
func stoppedRun(ctx context.Context, err error, building bool) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	var exit *exitError
	if errors.As(err, &exit) && exit.code == ExitBusy && !errors.Is(err, context.Canceled) {
		return err // said already, by the phase that saw the stop (the slot wait)
	}
	if !building {
		return wrapExit(ExitBusy, fmt.Errorf("stopped before the build started; nothing was built, "+
			"recorded or signed (%v)", ctx.Err()))
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// Not wrapped: report would read it as a clean stop.
		return wrapExit(ExitBusy, fmt.Errorf("stopped while building; the run did not finish (%v)", err))
	}
	return err
}

func runRunPhases(ctx context.Context, args []string, io IO, building *bool) error {
	fs := newFlagSet("run", io)
	sha := fs.String("sha", "", `commit to build; "HEAD" and other commit-ish values are resolved`)
	event := fs.String("event", "", "pull_request, push or tag")
	fork := fs.Bool("fork", false, "treat the head as untrusted")
	ref := fs.String("ref", "", "ref the commit was found on, e.g. refs/heads/main")
	dir := fs.String("dir", "", "repository directory")
	pipelinePath := fs.String("pipeline", "", "pipeline file (default <dir>/.kiln.yaml)")
	pr := fs.Int("pr", 0, "pull request number; resolves --fork from the api when a token is present")
	quiet := fs.Bool("quiet", false, "do not stream subprocess output")
	replace := fs.String("replace-unproven", "",
		"images of a tag's release to rebuild, and move the tags of, when this run finds them published without their proof: "+
			"image@sha256:<digest> each, the digest the refusal named (comma list)")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}

	if strings.TrimSpace(*sha) == "" {
		return failWith(ExitUsage, "--sha is required (use --sha HEAD for the current commit)")
	}
	parsedEvent, ok := isolation.ParseEvent(*event)
	if !ok {
		return failWith(ExitUsage, "--event must be pull_request, push or tag, got %q", *event)
	}
	prNum, err := prNumber(*ref, *pr)
	if err != nil {
		return wrapExit(ExitUsage, err)
	}
	replaced, err := replaceUnproven(*replace, parsedEvent)
	if err != nil {
		return wrapExit(ExitUsage, err)
	}

	deps, err := boot.Build(ctx, boot.Options{
		Dir:          *dir,
		PipelinePath: *pipelinePath,
		Output:       quietOr(*quiet, os.Stderr),
	})
	if err != nil {
		return wrapExit(ExitConfig, err)
	}

	resolved, err := worktree.ResolveSHA(ctx, deps.Runner, deps.Dir, *sha)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}

	// A one-shot run was asked for explicitly, so a busy repository is a
	// refusal rather than a shrug: the operator wants to know their command
	// did not happen.
	//
	// The repository first, then the machine: waiting for a build slot while
	// holding the checkout keeps a box's tick from building the same commit
	// in the meantime.
	holder := "kiln run " + deps.Dir + " --sha " + run.ShortSHA(resolved)
	return withRepoLock(deps.Dir, "kiln run --sha "+run.ShortSHA(resolved), busyRefusal,
		func() error {
			entry := handEntry(ctx, deps, holder, defaultRef(*ref, parsedEvent, prNum), resolved, parsedEvent)
			return runOne(ctx, deps, io, runGate(deps, parsedEvent), entry, parsedEvent, resolved,
				resolveFork(ctx, deps, parsedEvent, *fork, prNum), defaultRef(*ref, parsedEvent, prNum), replaced, building)
		})
}

// runOne runs the commit, holding the repository: a same-repository pull
// request whose own trusted note stands in for its gate without a build
// slot (#398), anything else once admitted.
func runOne(
	ctx context.Context, deps *boot.Deps, io IO, gate slotGate, entry ports.QueueEntry,
	event isolation.Event, sha string, fork bool, ref string, replace []string, building *bool,
) error {
	if event == isolation.EventPullRequest && !fork {
		*building = true
		r, err := deps.Engine.Execute(ctx, engine.Request{
			SHA: sha, Event: event, Ref: ref, Repo: repoName(deps), Dir: deps.Dir,
			Pipeline: deps.Pipeline, Output: deps.Output(), ByHand: true, Slotless: true,
		})
		if !errors.Is(err, engine.ErrNeedsSlot) {
			printRun(io, r)
			return classify(err)
		}
		*building = false
	}
	return withBuildSlot(ctx, gate, entry, func(slot ports.BuildSlot) error {
		*building = true
		return executeRun(ctx, deps, io, slot, event, sha, fork, ref, replace)
	})
}

// replaceUnproven reads --replace-unproven: the images of a tag's release
// the operator lets this run rebuild when it finds them published without
// their proof (#374).
func replaceUnproven(flag string, event isolation.Event) ([]string, error) {
	if strings.TrimSpace(flag) == "" {
		return nil, nil
	}
	if event != isolation.EventTag {
		return nil, errors.New("--replace-unproven applies only to a tag's release (--event tag)")
	}
	var images []string
	for _, i := range strings.Split(flag, ",") {
		i = strings.TrimSpace(i)
		if i == "" {
			return nil, fmt.Errorf("--replace-unproven %q holds an empty image name", flag)
		}
		image, digest, ok := strings.Cut(i, "@")
		if !ok || image == "" || !isSHA256Digest(digest) {
			return nil, fmt.Errorf("--replace-unproven %q: name each image with the digest it replaces, "+
				"image@sha256:<64 hex>, as the refusal named it", i)
		}
		images = append(images, i)
	}
	return images, nil
}

// executeRun is the body of a locked run.
func executeRun(
	ctx context.Context, deps *boot.Deps, io IO, slot ports.BuildSlot,
	event isolation.Event, sha string, fork bool, ref string, replace []string,
) error {
	r, execErr := deps.Engine.Execute(ctx, engine.Request{
		Slot:     slot,
		SHA:      sha,
		Event:    event,
		Fork:     fork,
		Ref:      ref,
		Repo:     repoName(deps),
		Dir:      deps.Dir,
		Pipeline: deps.Pipeline,
		Output:   deps.Output(),
		ByHand:   true,
		// The operator's word only: never read from the plan or the clone.
		ReplaceUnproven: replace,
	})

	printRun(io, r)
	return classify(execErr)
}

// busyRefusal is the shared "somebody else has it" answer for the commands
// that were asked for explicitly and must not silently do nothing.
func busyRefusal(h fmt.Stringer) error {
	return failWith(ExitBusy, "%v", busyErr(h))
}

// resolveFork decides the fork flag.
//
// The flag is a floor, never a ceiling: --fork forces untrusted, and nothing —
// not the API, not the absence of a token — can turn it back off. An operator
// who has said "treat this as hostile" must be obeyed.
func resolveFork(ctx context.Context, deps *boot.Deps, event isolation.Event, flagFork bool, pr int) bool {
	if flagFork {
		return true
	}
	if event != isolation.EventPullRequest {
		return false
	}
	if pr > 0 {
		return deps.ResolvePullFork(ctx, pr)
	}
	if !deps.ChecksEnabled() {
		// A pull request that cannot be identified is a pull request that
		// cannot be trusted.
		deps.Log.Warn("no github token: treating this pull request as a fork",
			"effect", "no secrets, no publish, no provenance skip")
		return boot.ForkUnknown
	}
	// A token exists but no number was given, so there is nothing to look up.
	// Same reasoning: unknown means untrusted.
	deps.Log.Warn("no --pr number: treating this pull request as a fork",
		"hint", "pass --pr N to let kiln resolve fork status from the api")
	return boot.ForkUnknown
}

// prNumber is the pull request a run is for: --pr, or the number in a
// refs/pull/N/head ref. Without one, resolveFork cannot ask the API and must
// treat a same-repo pull request as a fork — which is what happened to every
// hand re-run of a box's PR that passed only --ref.
func prNumber(ref string, flag int) (int, error) {
	fromRef := forge.PullFromRef(ref)
	switch {
	case fromRef == 0:
		return flag, nil
	case flag == 0 || flag == fromRef:
		return fromRef, nil
	default:
		return 0, fmt.Errorf("--ref %s names pull request %d but --pr is %d", ref, fromRef, flag)
	}
}

// defaultRef supplies a ref when the caller omitted one. The ref decides the
// semver tag and scopes watch's already-built check, so leaving it empty
// quietly changes behaviour rather than failing.
func defaultRef(ref string, event isolation.Event, pr int) string {
	if ref != "" {
		return ref
	}
	if event == isolation.EventPullRequest && pr > 0 {
		return "refs/pull/" + strconv.Itoa(pr) + "/head"
	}
	return ""
}

func repoName(deps *boot.Deps) string {
	return deps.RepoName()
}

// quietOr returns the stream to forward subprocess output to, or nothing.
//
// The return type is io.Writer, not *os.File, and that matters: a nil
// *os.File assigned into an io.Writer is a *non-nil* interface holding a nil
// pointer, so every "is output configured?" check downstream says yes and the
// first byte written fails with "invalid argument". Returning an untyped nil
// keeps `--quiet` genuinely quiet.
func quietOr(quiet bool, w io.Writer) io.Writer {
	if quiet {
		return nil
	}
	return w
}

// classify maps a run failure onto an exit code.
//
// A rejected change and a broken toolchain are different problems for
// different people: the first needs a developer to fix their code, the second
// needs an operator to fix a machine. Cron can act on the difference.
func classify(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, engine.ErrPhaseTimeout):
		// A machine problem, not a code problem: the same bucket as a missing
		// toolchain, so an operator alerting on 3 hears about it.
		return wrapExit(ExitConfig, err)
	case errors.Is(err, ports.ErrGateFailed):
		return wrapExit(ExitFailed, err)
	case errors.Is(err, ports.ErrToolMissing), errors.Is(err, ports.ErrGateUnavailable),
		errors.Is(err, ports.ErrGateKilled), errors.Is(err, publish.ErrToolMissing):
		// The gate never ran. Same bucket as a missing toolchain, and
		// deliberately not ExitFailed: that would say the change was rejected,
		// which is a claim nothing here is entitled to make.
		return wrapExit(ExitConfig, err)
	default:
		return wrapExit(ExitError, err)
	}
}

// printRun renders the outcome as a short human summary. Machine-readable
// detail lives in the JSON log on stderr and in the ledger.
func printRun(io IO, r *run.Run) {
	if r == nil {
		return
	}
	io.printf("run     %s\n", r.ID)
	io.printf("commit  %s", run.ShortSHA(r.SHA))
	if r.Ref != "" {
		io.printf(" on %s", r.Ref)
	}
	io.printf("\nevent   %s", r.Event)
	if r.Fork {
		io.print(" (fork: no secrets, no publish)")
	}
	io.printf("\nphase   %s\n", r.Phase)

	switch {
	case r.ProvenBy != "":
		io.printf("prove   satisfied by the trusted proof of %s (identical tree; no gate ran)\n", run.ShortSHA(r.ProvenBy))
	case r.Skipped:
		io.print("prove   satisfied by a trusted warden note\n")
	}
	printReattested(io, r)
	if r.Digest != "" {
		io.printf("digest  %s\n", r.Digest)
		for _, tag := range r.Tags {
			io.printf("tag     %s\n", tag)
		}
	}
	if r.Error != "" {
		io.printf("error   %s\n", r.Error)
	}
	io.printf("took    %s\n", r.Duration().Round(1e6))
}

// isSHA256Digest reports whether d is sha256: and 64 lowercase hex digits.
func isSHA256Digest(d string) bool {
	hex, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(hex) != 64 {
		return false
	}
	for _, c := range hex {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

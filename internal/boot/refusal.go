package boot

import (
	"context"
	"errors"

	"go.klarlabs.de/kiln/internal/application/ports"
	apprefusal "go.klarlabs.de/kiln/internal/application/refusal"
	"go.klarlabs.de/kiln/internal/infrastructure/checks"
	"go.klarlabs.de/kiln/internal/infrastructure/credstore"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/refusal"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// ReportRefusal says, for a box whose boot a guard refused (cause), that
// it refuses to build (#351): on the forge, on every commit this tick
// would have built, and in the box's record. It runs nothing from the
// machine but what is pinned by absolute path (the credential store),
// since the tools may be what changed: the repository comes from the
// box's settings, the commits from the forge's API. A cause that is no
// guard's refusal reports nothing.
func ReportRefusal(ctx context.Context, opts Options, branchesOnly bool, cause error) error {
	return reportRefusal(ctx, opts, branchesOnly, cause, refusalClient)
}

// clientFunc builds the client a refused box tells the forge with.
type clientFunc func(ctx context.Context, env envconfig.Env, dir, remote string, fleet bool, log ports.Logger) (*github.Client, error)

func reportRefusal(ctx context.Context, opts Options, branchesOnly bool, cause error, newClient clientFunc) error {
	r, ok := ports.RefusalOf(cause)
	if !ok {
		return nil
	}
	env := envconfig.Load()
	if opts.Env != nil {
		env = *opts.Env
	}
	if err := env.Validate(); err != nil {
		return err
	}
	log := opts.Log
	if log == nil {
		log = obs.New(env.LogLevel)
	}
	dir, err := resolveDir(opts.Dir, env.Dir)
	if err != nil {
		return err
	}
	path, err := refusal.PathFor(env.ToolGuardDir, dir)
	if err != nil {
		return err
	}
	notice := &refusal.Notice{Path: path, Log: log}
	// A record that cannot be saved (a full disk) does not stop the
	// telling: the commits are told, and both errors come back. The next
	// tick, finding no record, tells them again.
	noteErr := notice.Note(r)
	pipeline, _, err := loadPipeline(dir, opts.PipelinePath)
	if err != nil {
		return errors.Join(noteErr, err)
	}
	client, err := newClient(ctx, env, dir, pipeline.Watch.Remote, opts.Fleet, log)
	if err != nil || client == nil {
		return errors.Join(noteErr, err)
	}
	notice.Checks = checks.NewGitHub(client, log)
	// The ledger is a local file: reading it runs no tool.
	box := apprefusal.Box{Ledger: store.NewFile(resolveDB(env.DB, dir))}
	return errors.Join(noteErr, apprefusal.Report(ctx, client, notice, box, pipeline, branchesOnly, r))
}

// errNoForge says a refusing box cannot tell the forge: it has no token or
// no repository. Its refusal is recorded all the same.
var errNoForge = errors.New("this box has no github token or repository: its refusal is recorded, and no commit is told")

// refusalClient is the box's GitHub client, built as Build builds it but
// from its settings alone: no git.
func refusalClient(ctx context.Context, env envconfig.Env, dir, remote string, fleet bool, log ports.Logger) (*github.Client, error) {
	// The repository first: a box that names none reads no credential.
	// The runners are only kept on the pin, never run here.
	pin := pinRemote(execx.NewSystem(), execx.NewSystem(), dir, remote, env, fleet)
	repo, _, err := operatorRepository(pin, env, fleet)
	if err != nil {
		return nil, errors.Join(errNoForge, err)
	}
	app, err := githubApp(env)
	if err != nil {
		return nil, err
	}
	if app == nil && env.Token == "" {
		env.Token = storedToken(ctx, credstore.New(execx.NewSystem()), log)
	}
	client := buildClient(env, repo, app, log)
	if client == nil || !client.Enabled() {
		return nil, errNoForge
	}
	return client, nil
}

// BoxDir is the directory of the box opts names, resolved as Build
// resolves it, running nothing.
func BoxDir(opts Options) (string, error) {
	env := envconfig.Load()
	if opts.Env != nil {
		env = *opts.Env
	}
	return resolveDir(opts.Dir, env.Dir)
}

// RefusalRecord is the refusal on record for the box opts names, and its
// directory; ok is false when it records none.
func RefusalRecord(opts Options) (rec refusal.Record, dir string, ok bool, err error) {
	env := envconfig.Load()
	if opts.Env != nil {
		env = *opts.Env
	}
	if dir, err = resolveDir(opts.Dir, env.Dir); err != nil {
		return refusal.Record{}, "", false, err
	}
	path, err := refusal.PathFor(env.ToolGuardDir, dir)
	if err != nil {
		return refusal.Record{}, dir, false, err
	}
	rec, ok, err = refusal.Read(path)
	return rec, dir, ok, err
}

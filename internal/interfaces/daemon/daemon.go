// Package daemon is Kiln's optional HTTP surface.
//
// Cron plus `kiln watch --once` remains the default, and nothing in Kiln needs
// this to work. kilnd exists for operators who already run a process and would
// rather receive GitHub deliveries than poll for them.
//
// Two things are non-negotiable here, because an HTTP endpoint that builds and
// signs artifacts is a very attractive target:
//
//   - Every non-probe route requires the bearer token, and the server refuses
//     to boot without one. There is no anonymous mode to forget to turn off.
//   - Every webhook delivery must carry a valid HMAC. A server with no secret
//     configured rejects deliveries exactly as loudly as one given a forged
//     signature.
package daemon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"

	"go.klarlabs.de/kiln/internal/application/admission"
	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/forge"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcli"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/loadavg"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
	"go.klarlabs.de/kiln/internal/interfaces/mcpsrv"
)

// MaxBodyBytes bounds a request body. A webhook payload is a few hundred
// kilobytes at the very worst; anything larger is either a mistake or an
// attempt to exhaust memory.
const MaxBodyBytes = 4 << 20

// BackgroundTimeout bounds a webhook-triggered build, from its admission.
//
// GitHub's ten-second delivery window is not the build budget: the handler
// answers 202 immediately and the build continues on its own context, which
// therefore needs a deadline of its own or a hung docker pull would pin a
// goroutine forever. It starts once the build is admitted: the time spent
// waiting for the machine is AdmissionWait's, so a build admitted late is
// not killed mid-gate and recorded as the box's fault (#250 review).
const BackgroundTimeout = 60 * time.Minute

// DefaultAdmissionWait is how long a webhook build waits for the machine to
// admit it, asking again while it is busy, before it is given up.
const DefaultAdmissionWait = 60 * time.Minute

// Server is the HTTP surface.
type Server struct {
	Deps *boot.Deps
	Log  ports.Logger

	// Token authorizes the JSON API. Required.
	Token string
	// WebhookSecret authenticates GitHub deliveries. Empty disables the
	// webhook route by rejecting everything it receives.
	WebhookSecret string

	// background tracks in-flight webhook builds so Shutdown can wait for them.
	background sync.WaitGroup
	// runs admits one synchronous POST /v1/run at a time.
	runs chan struct{}

	// Admission is the machine's line and build slots, which every run waits
	// in by the same rules as kiln run and the watch (#196).
	Admission admission.Gate
	// BusyRetry is how long a webhook build on a busy machine waits before
	// it asks again, keeping its place. Zero is DefaultBusyRetry.
	BusyRetry time.Duration
	// AdmissionWait bounds how long a webhook build waits to be admitted.
	// Zero is DefaultAdmissionWait.
	AdmissionWait time.Duration
	// admissionCtx replaces the admission wait's context, for a test.
	admissionCtx func() (context.Context, context.CancelFunc)
	// BuildTimeout bounds a webhook build once admitted. Zero is
	// BackgroundTimeout.
	BuildTimeout time.Duration
}

// ErrMachineBusy reports a run the machine did not admit within its wait:
// every build slot taken, the load too high, or a newer revision of the ref
// in line. Not a failure of the commit; ask again later.
var ErrMachineBusy = errors.New("the machine is busy")

// ErrNoToken reports a server that would have booted without authentication.
var ErrNoToken = errors.New("KILN_TOKEN is required: kilnd builds and signs artifacts, so it never serves anonymously")

// New builds a server, refusing to construct one that cannot authenticate.
func New(deps *boot.Deps, token, webhookSecret string, log ports.Logger) (*Server, error) {
	if strings.TrimSpace(token) == "" {
		return nil, ErrNoToken
	}
	if log == nil {
		log = obs.Discard()
	}
	s := &Server{
		Deps: deps, Log: log, Token: token, WebhookSecret: webhookSecret,
		runs: make(chan struct{}, 1),
	}
	if deps != nil {
		s.Admission = deps.Admission(loadavg.System{}, lock.DefaultSlotWait)
	}
	return s, nil
}

// Handler builds the route table.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Load balancers and container runtimes can call both probes without a token.
	// /readyz includes the clone path in its response.
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)

	mux.Handle("POST /v1/run", s.authed(s.handleRun))
	mux.Handle("GET /v1/runs/{id}", s.authed(s.handleGetRun))
	mux.Handle("GET /v1/runs", s.authed(s.handleListRuns))

	// The webhook authenticates with an HMAC instead of the bearer token:
	// GitHub cannot send one, and the signature is the stronger check anyway
	// because it covers the body.
	mux.HandleFunc("POST /v1/github/webhook", s.handleWebhook)

	return mux
}

// Shutdown waits for in-flight webhook builds, bounded by ctx.
//
// Without this, SIGTERM would kill a build midway through a push and leave a
// half-written registry and an in-progress check that never concludes.
func (s *Server) Shutdown(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.background.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("daemon: gave up waiting for in-flight builds: %w", ctx.Err())
	}
}

// authed wraps a handler with bearer authentication.
func (s *Server) authed(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			// No detail: a caller who does not have the token learns nothing
			// from the difference between "missing" and "wrong".
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r)
	})
}

func (s *Server) authorized(r *http.Request) bool {
	header := r.Header.Get("Authorization")
	scheme, provided, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	// Constant time: a byte-by-byte comparison leaks the token one character
	// at a time to anyone willing to measure.
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(provided)), []byte(s.Token)) == 1
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReady reports whether this process could actually build something.
//
// Liveness and readiness differ here in a way that matters: a kilnd whose
// warden is missing is alive but useless, and a load balancer should know that
// before it sends work.
func (s *Server) handleReady(w http.ResponseWriter, _ *http.Request) {
	body := map[string]any{
		"status":    "ready",
		"directory": s.Deps.Dir,
		"pipeline":  s.Deps.PipelineFound,
	}
	if _, err := s.Deps.Runner.LookPath(s.Deps.Env.Warden); err != nil {
		body["status"] = "degraded"
		body["reason"] = s.Deps.Env.Warden + " is not installed: no commit can be gated"
		writeJSON(w, http.StatusServiceUnavailable, body)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// runRequest is the JSON body of POST /v1/run.
type runRequest struct {
	SHA   string `json:"sha"`
	Event string `json:"event"`
	Ref   string `json:"ref,omitempty"`
	Fork  bool   `json:"fork,omitempty"`
	PR    int    `json:"pr,omitempty"`
}

// handleRun executes synchronously.
//
// Synchronous because the caller is an operator or a script that asked for
// this specific build and wants its verdict. The asynchronous path exists for
// webhooks, where the caller is GitHub and has a ten-second patience.
func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	var req runRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	event, ok := isolation.ParseEvent(req.Event)
	if !ok {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("event must be pull_request, push or tag, got %q", req.Event))
		return
	}
	if strings.TrimSpace(req.SHA) == "" {
		writeError(w, http.StatusBadRequest, "sha is required")
		return
	}

	claim, err := s.Deps.CheckClaim(r.Context(), event, req.Ref, req.SHA)
	if err != nil {
		writeClaimError(w, err)
		return
	}
	ref := claim.Ref

	pr := req.PR
	if fromRef := forge.PullFromRef(req.Ref); fromRef > 0 {
		if pr != 0 && pr != fromRef {
			writeError(w, http.StatusBadRequest,
				fmt.Sprintf("ref %s names pull request %d but pr is %d", req.Ref, fromRef, pr))
			return
		}
		pr = fromRef
	}

	// One synchronous run at a time. The request is held open for a whole
	// build; a second caller is turned away rather than queued behind the
	// repository lock, so one token cannot pin the box with stacked builds.
	// Webhook builds are not affected: they answer 202 and wait on the lock.
	select {
	case s.runs <- struct{}{}:
		defer func() { <-s.runs }()
	default:
		writeError(w, http.StatusTooManyRequests, "another run is already in progress on this box")
		return
	}

	// The commit the claim was checked for, never req.SHA again: a
	// commit-ish like "main" resolved twice can name two commits.
	run, err := s.execute(r.Context(), github.Job{
		SHA: claim.SHA, Ref: ref, Event: event, Fork: req.Fork,
	}, pr, 0)
	if errors.Is(err, ErrMachineBusy) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil && run.ID == "" {
		// Nothing ran: a bad commit, an unreadable repository.
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// A failed build is a result, not an HTTP error: the caller needs the
	// record to see which phase failed. Read `succeeded`.
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, err := s.Deps.Store.Get(id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no run %q", id))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, mcpsrv.FromRun(rec))
}

func (s *Server) handleListRuns(w http.ResponseWriter, _ *http.Request) {
	runs, err := s.Deps.Store.List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]mcpsrv.RunOutput, 0, len(runs))
	for _, r := range runs {
		out = append(out, mcpsrv.FromRun(r))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleWebhook accepts a GitHub delivery.
func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read body")
		return
	}

	if err := github.VerifySignature(s.WebhookSecret, body, r.Header.Get(github.SignatureHeader)); err != nil {
		// 401 for both a forged signature and an unconfigured secret. An
		// endpoint with no secret lets anybody on the internet make this
		// machine build and sign a commit of their choosing.
		s.Log.Warn("rejected webhook delivery", "err", err, "remote", r.RemoteAddr)
		writeError(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	eventType := r.Header.Get(github.EventHeader)
	job, err := github.ParseDelivery(eventType, body)
	if err == nil {
		job, err = s.admitDelivery(r.Context(), job)
	}
	if errors.Is(err, github.ErrIgnored) {
		// Accepted and deliberately not acted on. A 4xx here would show up as
		// a red delivery in the repository settings for an entirely normal
		// event, and an operator would go looking for a bug.
		s.Log.Debug("ignored delivery", "event", eventType, "reason", err)
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "ignored", "reason": err.Error()})
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 202 now, build later. GitHub's ten-second delivery window is not the
	// build budget, and a delivery that times out gets retried — which would
	// mean building the same commit twice.
	s.startBackground(job)
	writeJSON(w, http.StatusAccepted, map[string]string{
		"status": "accepted",
		"sha":    job.SHA,
		"ref":    job.Ref,
		"event":  job.Event.String(),
	})
}

// startBackground runs a job on a context detached from the request.
func (s *Server) startBackground(job github.Job) {
	s.background.Add(1)
	go func() {
		defer s.background.Done()

		ctx, cancel := s.admissionContext()
		defer cancel()

		out, err := s.executeWhenAdmitted(ctx, job)
		if err != nil {
			s.Log.Error("webhook build failed",
				"sha", job.SHA, "ref", job.Ref, "event", job.Event.String(), "err", err)
			return
		}
		s.Log.Info("webhook build complete",
			"run", out.ID, "sha", job.SHA, "ref", job.Ref, "digest", out.Digest)
	}()
}

// admissionContext is what a webhook build waits for admission in:
// AdmissionWait from now. A test replaces it to end the wait at a moment
// of its choosing rather than after real seconds (#347).
func (s *Server) admissionContext() (context.Context, context.CancelFunc) {
	if s.admissionCtx != nil {
		return s.admissionCtx()
	}
	wait := s.AdmissionWait
	if wait <= 0 {
		wait = DefaultAdmissionWait
	}
	return context.WithTimeout(context.Background(), wait)
}

// DefaultBusyRetry is how long a webhook build on a busy machine waits before
// it asks for a slot again.
const DefaultBusyRetry = time.Minute

// executeWhenAdmitted runs a webhook build, asking again while the machine is
// full or loaded, until the build's deadline (#250 review). The delivery was
// answered 202 before it was admitted and nobody resends it: on a box with no
// watch, a push to main or a tag dropped here would never be built. Each ask
// takes the place the last one kept. A newer revision of the ref ends it.
// ctx bounds the wait; the build, once admitted, has a BuildTimeout of its
// own.
func (s *Server) executeWhenAdmitted(ctx context.Context, job github.Job) (mcpsrv.RunOutput, error) {
	every := s.BusyRetry
	if every <= 0 {
		every = DefaultBusyRetry
	}
	for {
		out, err := s.execute(ctx, job, 0, s.buildTimeout())
		if !errors.Is(err, ErrMachineBusy) || errors.Is(err, ports.ErrSuperseded) {
			return out, err
		}
		s.Log.Info("the machine is busy: asking again for this webhook build",
			"sha", job.SHA, "ref", job.Ref, "in", every, "err", err)
		select {
		case <-ctx.Done():
			return out, fmt.Errorf("%w (gave up at the build's deadline)", err)
		case <-time.After(every):
		}
	}
}

// buildTimeout is the budget of a webhook build from its admission.
func (s *Server) buildTimeout() time.Duration {
	if s.BuildTimeout > 0 {
		return s.BuildTimeout
	}
	return BackgroundTimeout
}

// execute resolves the commit and runs the engine under the repository lock.
//
// ctx bounds everything up to admission. A positive budget gives the build,
// once admitted, a deadline of its own, detached from ctx's: a build
// admitted at the end of a long wait still gets all of it. Zero runs the
// build on ctx, as a synchronous request does.
//
// kilnd is the surface most likely to be handed concurrent work: GitHub
// delivers a push and a pull_request within the same second all the time, and
// each starts its own background build. Without the lock they would race each
// other's worktrees and ledger writes on one checkout.
func (s *Server) execute(ctx context.Context, job github.Job, pr int, budget time.Duration) (mcpsrv.RunOutput, error) {
	d := s.Deps

	// A push or tag job carries the full object id its claim was checked
	// for (boot.Claim); anything else could resolve to another commit now.
	if job.Event != isolation.EventPullRequest && !boot.IsObjectID(job.SHA) {
		return mcpsrv.RunOutput{}, fmt.Errorf("a %s run builds the commit its claim was checked for, not %q",
			job.Event, job.SHA)
	}
	sha, err := worktree.ResolveSHA(ctx, d.Runner, d.Dir, job.SHA)
	if err != nil {
		return mcpsrv.RunOutput{}, fmt.Errorf("resolve %s: %w", job.SHA, err)
	}

	// On a shared user, the user's run lock first, as every entry point
	// takes it (ADR 0017 amendment 1).
	userLock, err := s.userLock(ctx, d.Dir)
	if err != nil {
		return mcpsrv.RunOutput{}, err
	}
	defer func() { _ = userLock.Release() }()

	l, err := s.repoLock(ctx)
	if err != nil {
		return mcpsrv.RunOutput{}, err
	}
	defer func() { _ = l.Release() }()

	fork := job.Fork
	if !fork && job.Event == isolation.EventPullRequest {
		if pr > 0 {
			fork = d.ResolvePullFork(ctx, pr)
		} else {
			// Nothing to look up, so nothing to say the head is ours. The
			// permissive guess would hand the box's credentials to whoever
			// wrote the head; the conservative one costs a re-prove.
			s.Log.Warn("no pull request number: treating this pull request as a fork",
				"sha", job.SHA, "ref", job.Ref,
				"hint", `send "pr": N or "ref": "refs/pull/N/head"`)
			fork = boot.ForkUnknown
		}
	}

	// The repository first, then the machine, as kiln run does: a run waits
	// in the machine's line, holding no slot, and builds once admitted
	// (#196). A machine still full or loaded is ErrMachineBusy: nothing about
	// the commit was judged.
	slot, err := s.Admission.Admit(ctx, ports.QueueEntry{
		Holder: "kilnd " + d.Dir + " " + job.Event.String() + " " + job.Ref,
		Repo:   repoName(d), Ref: job.Ref, SHA: sha,
		Priority:   admission.PriorityFor(job.Event),
		Supersedes: admission.Supersedes(ctx, gitcli.New(d.Runner), d.Dir, sha, false),
	}, "ref", job.Ref, "sha", sha)
	switch {
	case errors.Is(err, ports.ErrNoBuildSlot), errors.Is(err, ports.ErrMachineLoaded), errors.Is(err, ports.ErrSuperseded):
		return mcpsrv.RunOutput{}, fmt.Errorf("%w: %w", ErrMachineBusy, err)
	case err != nil:
		return mcpsrv.RunOutput{}, fmt.Errorf("admission: %w", err)
	}
	defer func() { _ = slot.Release() }()
	if budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()
	}

	output := &tailBuffer{max: maxLoggedOutput}
	rec, execErr := d.Engine.Execute(ctx, engine.Request{
		Slot:     slot,
		SHA:      sha,
		Event:    job.Event,
		Fork:     fork,
		Ref:      job.Ref,
		Repo:     repoName(d),
		Dir:      d.Dir,
		Pipeline: d.Pipeline,
		Output:   output,
	})
	run := mcpsrv.FromRun(rec)
	if execErr != nil {
		// The run record says which phase failed; only the output says
		// which step inside it, and kilnd has no terminal to show it on.
		s.Log.Error("run failed",
			"run", run.ID, "sha", sha, "event", job.Event.String(),
			"err", execErr, "output_tail", output.String())
	}
	return run, execErr
}

// maxLoggedOutput bounds how much of a failed run's output reaches the log.
// The end is what names the failing step; a whole race-enabled test suite's
// output in one log line would bury it.
const maxLoggedOutput = 16 << 10

// tailBuffer keeps the last max bytes written to it. The engine writes
// stdout and stderr from separate goroutines, hence the lock.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		b.buf = append(b.buf[:0], b.buf[over:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// repoLock waits for the repository, rather than refusing like the CLI does.
//
// A webhook delivery is work that arrived on its own schedule and cannot be
// retried by a human, so dropping it because another build was in flight would
// lose it. Waiting is bounded by the caller's context — the background build
// timeout — so a wedged holder cannot pile deliveries up forever.
func (s *Server) repoLock(ctx context.Context) (*lock.Lock, error) {
	path := lock.PathFor(s.Deps.Dir)
	const poll = 2 * time.Second

	for {
		l, err := lock.TryAcquire(path, "kilnd")
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, lock.ErrBusy) {
			return nil, err
		}

		s.Log.Debug("waiting for the repository lock", "holder", lock.ReadHolder(path).String())
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("gave up waiting for the repository lock: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
}

// userLock waits for the user's run lock on a shared user, like repoLock,
// bounded by ctx. Elsewhere it holds nothing (a nil *lock.UserHeld releases
// nothing).
func (s *Server) userLock(ctx context.Context, dir string) (*lock.UserHeld, error) {
	if !envconfig.SharedUserMarked() {
		return nil, nil
	}
	u, err := lock.ForThisUser()
	if err != nil {
		return nil, err
	}
	const poll = 2 * time.Second
	for {
		h, err := u.Acquire(filepath.Clean(dir), "kilnd "+dir)
		if !errors.Is(err, ports.ErrUserBusy) {
			return h, err
		}
		s.Log.Debug("waiting for the user's run lock", "busy", err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("gave up waiting for the user's run lock: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
}

func repoName(d *boot.Deps) string {
	return d.RepoName()
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	// Unknown fields are rejected for the same reason `.kiln.yaml` rejects
	// them: a typo that silently does nothing is worse than an error.
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid request body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// admitDelivery ignores a signed delivery that is not this box's to build
// (#144). The webhook secret may be shared across repositories, so the HMAC
// says GitHub sent it, not that it is for this clone; and a push to a branch
// the box does not watch is not a reviewed tip.
//
// It returns the job to build: for a push or a tag, at the commit the claim
// check resolved.
func (s *Server) admitDelivery(ctx context.Context, job github.Job) (github.Job, error) {
	own := s.Deps.RepoName()
	if own == "" {
		return job, fmt.Errorf("%w: this box does not know its repository, so it cannot tell whose delivery this is",
			github.ErrIgnored)
	}
	if !strings.EqualFold(job.Repo, own) {
		return job, fmt.Errorf("%w: delivery for %s, this box builds %s", github.ErrIgnored, job.Repo, own)
	}
	if job.Event == isolation.EventPush {
		watched := s.Deps.Pipeline.Watch.Ref
		if watched == "" {
			watched = "main"
		}
		if job.Ref != "refs/heads/"+watched {
			return job, fmt.Errorf("%w: push to %s; this box builds pushes to refs/heads/%s", github.ErrIgnored, job.Ref, watched)
		}
	}
	if job.Event == isolation.EventPush || job.Event == isolation.EventTag {
		// The same check a POST /v1/run claim gets: a push is the branch's
		// tip, a tag names the commit. A replayed old delivery names a commit
		// that is no longer the tip, and building it would re-sign it and
		// move :latest back.
		claim, err := s.Deps.CheckClaim(ctx, job.Event, job.Ref, job.SHA)
		if err != nil {
			return job, fmt.Errorf("%w: %v", github.ErrIgnored, err)
		}
		job.SHA = claim.SHA
	}
	return job, nil
}

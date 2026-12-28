// Package envconfig reads the KILN_* operator environment.
//
// The split between this and internal/config is deliberate and load-bearing.
// `.kiln.yaml` lives in the repository and is therefore attacker-controlled on
// a fork pull request; the environment lives on the operator's machine and is
// not. Anything that grants trust — trusted signing keys, tokens, the MCP
// run opt-in — must be read here and never from the pipeline file.
package envconfig

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/gocache"
	"go.klarlabs.de/kiln/internal/infrastructure/prune"
)

// Defaults for the values an operator usually leaves alone.
const (
	DefaultDB         = ".kiln/state.json"
	DefaultAddr       = "127.0.0.1:8088"
	DefaultWarden     = "warden"
	DefaultNox        = "nox"
	DefaultGoreleaser = "goreleaser"
	DefaultLogLevel   = "info"

	// DefaultPhaseTimeout bounds one phase — the gate, or one artifact's
	// publish. Generous, because a cold cross-compile of several targets is
	// legitimately slow; finite, because a hung docker pull would otherwise
	// pin a watcher until somebody noticed.
	DefaultPhaseTimeout = 45 * time.Minute

	// DefaultMaxParallel is how many kiln builds one machine runs at once.
	// One, because the box that prompted the limit — eight agents ticking
	// together on a Mac — could not survive two `go test -race` runs beside
	// docker builds without swapping. An operator with a bigger machine raises
	// it; nobody should have to discover the limit by running out of disk.
	DefaultMaxParallel = 1

	// DefaultOversubscribedLoad is the load per core at or above which a gate
	// rejection is inconclusive rather than the commit's. One build slot keeps
	// kiln's own work near one runnable process per core, so three means
	// something besides the gate is running two cores' worth of work for every
	// core. armada #251 failed at 7.0 and passed at 0.3.
	DefaultOversubscribedLoad = 3.0

	// DefaultAdmitLoad is the load per core a build waits to fall below
	// before its gate starts. Below DefaultOversubscribedLoad, so a gate that
	// starts has a core's worth of headroom before its result stops counting.
	DefaultAdmitLoad = 2.0

	// DefaultAdmitWait bounds that wait. With the 15-minute slot wait it keeps
	// a tick inside the half-hour box interval.
	DefaultAdmitWait = 10 * time.Minute

	// DefaultMinFreeGB is the free space a watch tick insists on. Enough to
	// link a race-instrumented test binary and write its build cache, which
	// is what failed first on a real box that ran out.
	DefaultMinFreeGB = 5
)

// Env is the resolved operator environment for one process.
type Env struct {
	// DB is the run ledger path (KILN_DB).
	DB string
	// Dry plans tags and skips every docker/cosign call (KILN_DRY=1).
	Dry bool
	// Warden, Nox and Goreleaser are the binary names Kiln shells out to.
	Warden     string
	Nox        string
	Goreleaser string
	// TrustedKeys are the signer keys a warden note must match before Kiln will
	// skip a re-prove. Operator-pinned; never sourced from a PR head.
	TrustedKeys []string
	// RetiredKeys are signer keys retired by a rotation, each
	// fingerprint@<full commit id of its last_signed> (KILN_RETIRED_KEYS,
	// #323): a proof one signed is lent only from that commit or an
	// ancestor. Operator-pinned like TrustedKeys; never sourced from a PR
	// head or a checkout.
	RetiredKeys []string
	// StatementRequire are the steps every delivered statement must show
	// executed on this box (KILN_STATEMENT_REQUIRE, ADR 0022), joined with
	// a plan's prove.require. Empty, the box builds from no statement.
	StatementRequire []string
	// StatementWait bounds how long a commit waits for its statement
	// (KILN_STATEMENT_WAIT). Zero is the engine's default, 24 hours.
	StatementWait time.Duration
	// CosignKey is the signing key for publish (KILN_COSIGN_KEY). Empty selects
	// keyless signing, which mints an ephemeral key against an OIDC identity.
	//
	// Keyless is the better default where an OIDC identity exists to prove —
	// a CI runner with a workload identity. It is unusable on a self-hosted
	// box: with no identity to present, cosign falls back to the device flow
	// and blocks on a browser nobody is in front of, which is a hang rather
	// than a failure and eventually expires mid-publish, leaving a tag with
	// some images signed and some not.
	//
	// The value is passed to cosign's --key, so it takes any form cosign does:
	// a file path, env://VAR, k8s://namespace/secret, or a KMS URI
	// (awskms://, gcpkms://, azurekms://, hashivault://). A KMS URI is the way
	// to keep the private key off the build box entirely.
	//
	// An encrypted key file additionally needs COSIGN_PASSWORD in the
	// environment; cosign reads that itself, and prompts without it — the same
	// hang in a different place.
	//
	// k8s:// is the exception: cosign reads the passphrase from the secret's
	// own `cosign.password` field, which is what
	// `cosign generate-key-pair k8s://…` writes, and does NOT consult
	// COSIGN_PASSWORD there. A secret carrying the passphrase under any other
	// name fails with a bare "decryption failed", which reads like a wrong key
	// rather than a misnamed field.
	//
	// The value must REFERENCE a key, never contain one. A PEM body here is
	// refused at startup by ValidateCosignKey: cosign would treat it as a
	// filename, fail, and the failing argument would reach the logs and the
	// git-tracked run ledger.
	CosignKey string
	// SigningIdentity names the keychain item holding the box's age identity
	// (KILN_SIGNING_IDENTITY=keychain:<box>). Set exactly when CosignKey is a
	// sops:// reference to the repository's encrypted key (ADR 0012). A
	// reference, never the identity itself.
	SigningIdentity string
	// SigningKeyFingerprint pins the repository key's public half
	// (KILN_SIGNING_KEY_FINGERPRINT=sha256:<hex>[,…]): a key the identity
	// opens is signed with only if it is pinned here. Required with a sops://
	// key.
	SigningKeyFingerprint string
	// CosignPublicKey is the path of KILN_COSIGN_KEY's public key
	// (KILN_COSIGN_PUBLIC_KEY), which a box proves what it published with
	// (#374). Never derived from the signing key.
	CosignPublicKey string
	// CosignSigningConfig and CosignTrustedRoot point cosign at a private
	// Sigstore instance (KILN_COSIGN_SIGNING_CONFIG, KILN_COSIGN_TRUSTED_ROOT):
	// a box on your own hardware that logs to your own transparency log rather
	// than the public one. Both or neither; see validateSigstore. Empty keeps
	// cosign's default, the public Sigstore instance.
	CosignSigningConfig string
	CosignTrustedRoot   string
	// BuildKitImage is the image a publish's builder runs
	// (KILN_BUILDKIT_IMAGE), named with its digest. Empty is kiln's pin.
	BuildKitImage string
	// Token authorizes GitHub Checks and the PR fork lookup. Without it, Kiln
	// posts no Checks and treats every pull request as a fork.
	Token string
	// GitHubAppID, GitHubAppInstallationID and GitHubAppKeyFile configure a
	// GitHub App, the recommended credential for a box: kiln mints
	// short-lived installation tokens from the app's private key, and they
	// take precedence over Token. All three or none.
	GitHubAppID             string
	GitHubAppInstallationID string
	GitHubAppKeyFile        string
	// PipelineFrom is KILN_PIPELINE_FROM: "" (a push to the watched ref
	// follows its commit's .kiln.yaml, ADR 0009), "operator" (the box's
	// checkout authors it for every run) or "commit" (ADR 0005).
	PipelineFrom string
	// ProofKey is KILN_PROOF_KEY: "" or "commit" (a proof covers its own
	// commit only), or "tree" (#191, warden ADR 0010).
	ProofKey string
	// SameTree is KILN_SAME_TREE: "" or "dry" (count ADR 0021's reuse
	// without skipping), or "off".
	SameTree string
	// Reattested is KILN_REATTESTED: "" or "off" (a re-attested note is
	// refused), "compare" (judged after the full gate, both recorded), or
	// "accept" (it stands in for the gate when every condition in
	// docs/isolation.md holds; otherwise the full gate runs).
	Reattested string
	// Repository is GITHUB_REPOSITORY, owner/name: the box's GitHub
	// repository when no github.com URL is pinned, and the remote's URL when
	// none is set (#220, #236). Never in a fleet.
	Repository string
	// RemoteURL is KILN_REMOTE_URL: the URL every trusted "which commit is
	// that ref" question asks (#220). `kiln box install` records it in the
	// unit. Never read from the clone, which an untrusted run can write.
	RemoteURL string
	// RemoteURLs is KILN_REMOTE_URLS: "<dir>=<url>" entries separated by
	// ";" or newlines, one per repository of a fleet (`kiln watch --repos`),
	// keyed by the directory as filepath.Abs and EvalSymlinks give it.
	RemoteURLs map[string]string
	// MCPAllowRun opts the MCP surface into push/tag runs (KILN_MCP_ALLOW_RUN=1).
	MCPAllowRun bool
	// Addr, DaemonToken and WebhookSecret configure kilnd.
	Addr          string
	DaemonToken   string
	WebhookSecret string
	// Dir is the repository kilnd operates on (KILN_DIR).
	Dir string
	// LogLevel sets the bolt level (KILN_LOG_LEVEL).
	LogLevel string
	// PhaseTimeout bounds each phase (KILN_PHASE_TIMEOUT). Zero disables the
	// bound, which an operator with a genuinely enormous build may want and
	// should have to ask for.
	PhaseTimeout time.Duration
	// BuildCacheMaxAge prunes docker build cache older than this
	// (KILN_BUILD_CACHE_MAX_AGE). Zero leaves the cache alone.
	//
	// A machine-level setting rather than a pipeline one: the daemon's cache
	// is shared by every repository on the box, so it cannot sensibly be
	// configured per repository.
	BuildCacheMaxAge time.Duration
	// GoCache is the kiln-owned Go build cache every gate, task and release
	// build uses (KILN_GOCACHE), or empty when kiln manages none: the
	// operator set GOCACHE themselves, or KILN_GOCACHE=off. See package
	// gocache for why box builds stopped sharing the operator's cache.
	GoCache string
	// GoCacheMaxSize caps GoCache after each tick's idle sweep
	// (KILN_GOCACHE_MAX_SIZE, e.g. 10GiB). Zero leaves only the idle sweep.
	GoCacheMaxSize int64
	// GoCacheTotalMaxSize caps every cache kiln claimed under the base
	// together (KILN_GOCACHE_TOTAL_MAX_SIZE, #367). Zero turns it off.
	GoCacheTotalMaxSize int64
	// GoCacheMinFree is the free space on the base's volume below which the
	// caches are trimmed further (KILN_GOCACHE_MIN_FREE). Zero turns it off.
	GoCacheMinFree int64
	// MaxParallel bounds concurrent builds across every kiln process of this
	// user on the machine (KILN_MAX_PARALLEL). Zero means no limit.
	//
	// Machine-level for the same reason as BuildCacheMaxAge: the CPU, memory
	// and disk being protected are shared by every repository on the box.
	MaxParallel int
	// OversubscribedLoad is the load per core at or above which a gate that
	// failed is inconclusive and retried, not the commit's failure
	// (KILN_OVERSUBSCRIBED_LOAD). Zero turns the check off.
	OversubscribedLoad float64
	// AdmitLoad is the load per core a build waits to fall below before it
	// starts (KILN_ADMIT_LOAD), in line and without a slot. Zero turns
	// admission off.
	AdmitLoad float64
	// AdmitWait bounds that wait (KILN_ADMIT_WAIT). A build still held at the
	// end is deferred to the next tick; zero defers at once.
	AdmitWait time.Duration
	// TickEvery is how often the box's schedule ticks (KILN_TICK_EVERY),
	// written by `kiln box install` from its --every. A deferred job's place
	// says when the box is back, so the box that just built waits for it
	// until then (#217). Zero: not known.
	TickEvery time.Duration
	// RerunRed is KILN_RERUN_RED: "" (today's behaviour) or "idle", which
	// holds an automatic rerun of a red pull request head until no other
	// build waits for the machine (#412).
	RerunRed string
	// SlotDir is where the build slots live (KILN_SLOT_DIR). Empty selects the
	// user's cache directory. Every process meant to share a limit must see
	// the same directory, so this is for the operator who needs to move it —
	// two accounts sharing one machine, or a test that must not queue behind
	// the real box it runs on.
	SlotDir string
	// SharedUser is KILN_SHARED_USER=1: other boxes run as this user too
	// (ADR 0017 amendment 1), and every run takes the user's run lock.
	SharedUser bool
	// SweepUnrecorded is KILN_SWEEP_UNRECORDED: "end" ends what a trusted
	// start's sweep without a record finds; anything else only logs it.
	SweepUnrecorded string
	// ToolGuardDir is where the tool guard keeps its records
	// (KILN_TOOLGUARD_DIR). Empty selects <user cache dir>/kiln/toolguard.
	// Every box of one user must see the same directory: a fork on one
	// plants for all of them (#167).
	ToolGuardDir string
	// GitGuardDir is where the git guard keeps its records
	// (KILN_GITGUARD_DIR). Empty selects <user cache dir>/kiln/gitguard.
	// Every box of one user must see the same directory: they share the
	// user's global git configuration (#141); a test sets its own (#263).
	GitGuardDir string
	// RetryDir and RetryUID are the operator's retry directory and the uid
	// that must own it and every request in it (KILN_RETRY_DIR,
	// KILN_RETRY_UID, ADR 0018), set in the unit of a box on its own user.
	// Unset, a box running as a login account reads <user config
	// dir>/kiln/retry as its own uid, and any other box reads none.
	RetryDir, RetryUID string
	// ToolGuardVendorTeams are the Developer ID team IDs whose signed
	// self-updates the tool guard lets through on macOS
	// (KILN_TOOLGUARD_VENDOR_TEAMS, separated by commas or spaces), as the
	// operator wrote them. Empty, the default, lets none through (#224).
	ToolGuardVendorTeams string
	// WardenSigner is KILN_WARDEN_SIGNER, the signer warden signs a source
	// summary with: "" or "local" for warden's own key, "ssh" for the SSH
	// key KILN_WARDEN_SSH_KEY names, as the repository's gate signs (#242).
	WardenSigner string
	WardenSSHKey string
	// GitFilters is KILN_GIT_FILTERS: the filter drivers a checkout may run
	// (#238). Empty runs none; "lfs" runs kiln's pinned git-lfs.
	GitFilters string
	// MinFree is the free disk space below which a watch tick builds nothing
	// (KILN_MIN_FREE_GB, in GiB). Zero disables the check.
	//
	// Machine-level for the same reason as the cache bound: every repository
	// on the box shares the disk.
	MinFree uint64
}

// Load reads the environment. It never fails: a missing variable is a default
// or an empty value, and the surfaces that actually require one (kilnd's
// bearer token) say so at boot with a message naming the variable.
func Load() Env { return LoadFrom(os.Getenv) }

// LoadFrom reads kiln's settings through get, as Load does from the process
// environment: doctor reads a box's installed unit with it (#383), so what
// it checks is what the box runs with, not the shell that runs doctor.
func LoadFrom(get func(string) string) Env {
	return Env{
		DB:          firstNonEmpty(get("KILN_DB"), DefaultDB),
		Dry:         truthy(get("KILN_DRY")),
		Warden:      firstNonEmpty(get("KILN_WARDEN"), DefaultWarden),
		Nox:         firstNonEmpty(get("KILN_NOX"), DefaultNox),
		Goreleaser:  firstNonEmpty(get("KILN_GORELEASER"), DefaultGoreleaser),
		TrustedKeys: splitList(get("KILN_TRUSTED_KEYS")),
		RetiredKeys: splitList(get("KILN_RETIRED_KEYS")),

		StatementRequire: splitList(get("KILN_STATEMENT_REQUIRE")),
		StatementWait:    duration(get("KILN_STATEMENT_WAIT"), 0),
		CosignKey:        strings.TrimSpace(get("KILN_COSIGN_KEY")),

		SigningIdentity:       strings.TrimSpace(get(VarSigningIdentity)),
		SigningKeyFingerprint: strings.TrimSpace(get("KILN_SIGNING_KEY_FINGERPRINT")),
		CosignPublicKey:       strings.TrimSpace(get("KILN_COSIGN_PUBLIC_KEY")),

		CosignSigningConfig: strings.TrimSpace(get("KILN_COSIGN_SIGNING_CONFIG")),
		CosignTrustedRoot:   strings.TrimSpace(get("KILN_COSIGN_TRUSTED_ROOT")),
		BuildKitImage:       strings.TrimSpace(get("KILN_BUILDKIT_IMAGE")),

		Token:      firstNonEmpty(get("GITHUB_TOKEN"), get("GH_TOKEN")),
		Repository: get("GITHUB_REPOSITORY"),
		RemoteURL:  strings.TrimSpace(get("KILN_REMOTE_URL")),
		RemoteURLs: ParseRemoteURLs(get("KILN_REMOTE_URLS")),

		GitHubAppID:             strings.TrimSpace(get(VarGitHubAppID)),
		GitHubAppInstallationID: strings.TrimSpace(get(VarGitHubAppInstallationID)),
		GitHubAppKeyFile:        strings.TrimSpace(get(VarGitHubAppKeyFile)),

		PipelineFrom: loadPipelineFrom(get(VarPipelineFrom)),
		ProofKey:     loadProofKey(get(VarProofKey)),
		SameTree:     loadSameTree(get(VarSameTree)),
		Reattested:   loadReattested(get(VarReattested)),

		MCPAllowRun:   truthy(get("KILN_MCP_ALLOW_RUN")),
		Addr:          firstNonEmpty(get("KILN_ADDR"), DefaultAddr),
		DaemonToken:   get("KILN_TOKEN"),
		WebhookSecret: get("KILN_WEBHOOK_SECRET"),
		Dir:           get("KILN_DIR"),
		LogLevel:      firstNonEmpty(get("KILN_LOG_LEVEL"), DefaultLogLevel),
		PhaseTimeout:  duration(get("KILN_PHASE_TIMEOUT"), DefaultPhaseTimeout),
		BuildCacheMaxAge: duration(
			get("KILN_BUILD_CACHE_MAX_AGE"), prune.DefaultBuildCacheMaxAge),
		GoCache:              goCache(get),
		GoCacheMaxSize:       size(get("KILN_GOCACHE_MAX_SIZE"), gocache.DefaultMaxSize),
		GoCacheTotalMaxSize:  size(get("KILN_GOCACHE_TOTAL_MAX_SIZE"), gocache.DefaultTotalMaxSize),
		GoCacheMinFree:       size(get("KILN_GOCACHE_MIN_FREE"), gocache.DefaultMinFree),
		MaxParallel:          count(get("KILN_MAX_PARALLEL"), DefaultMaxParallel),
		OversubscribedLoad:   ratio(get("KILN_OVERSUBSCRIBED_LOAD"), DefaultOversubscribedLoad),
		AdmitLoad:            ratio(get("KILN_ADMIT_LOAD"), DefaultAdmitLoad),
		AdmitWait:            duration(get("KILN_ADMIT_WAIT"), DefaultAdmitWait),
		TickEvery:            duration(get("KILN_TICK_EVERY"), 0),
		RerunRed:             strings.TrimSpace(get("KILN_RERUN_RED")),
		SlotDir:              strings.TrimSpace(get("KILN_SLOT_DIR")),
		SharedUser:           strings.TrimSpace(get("KILN_SHARED_USER")) == "1",
		SweepUnrecorded:      get("KILN_SWEEP_UNRECORDED"),
		ToolGuardDir:         strings.TrimSpace(get("KILN_TOOLGUARD_DIR")),
		GitGuardDir:          strings.TrimSpace(get("KILN_GITGUARD_DIR")),
		RetryDir:             strings.TrimSpace(get("KILN_RETRY_DIR")),
		RetryUID:             strings.TrimSpace(get("KILN_RETRY_UID")),
		ToolGuardVendorTeams: strings.TrimSpace(get("KILN_TOOLGUARD_VENDOR_TEAMS")),
		WardenSigner:         strings.TrimSpace(get("KILN_WARDEN_SIGNER")),
		WardenSSHKey:         strings.TrimSpace(get("KILN_WARDEN_SSH_KEY")),
		GitFilters:           strings.TrimSpace(get("KILN_GIT_FILTERS")),
		MinFree:              gibibytes(get("KILN_MIN_FREE_GB"), DefaultMinFreeGB),
	}
}

func goCache(get func(string) string) string {
	operator := get("GOCACHE")
	return gocache.Resolve(get("KILN_GOCACHE"), operator, operator != "", func() (string, error) { return userCacheDir(get) })
}

// userCacheDir is os.UserCacheDir as seen through get: the HOME and
// XDG_CACHE_HOME of whatever environment get reads (a box's unit, #383).
func userCacheDir(get func(string) string) (string, error) {
	if runtime.GOOS != "darwin" {
		if x := get("XDG_CACHE_HOME"); filepath.IsAbs(x) {
			return x, nil
		}
	}
	home := get("HOME")
	if !filepath.IsAbs(home) {
		return "", errors.New("neither $XDG_CACHE_HOME nor $HOME is defined")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Caches"), nil
	}
	return filepath.Join(home, ".cache"), nil
}

// size parses a byte count with an optional binary unit — 10GiB, 512MiB, 2G,
// or bare bytes. Units are powers of 1024 whether or not the "i" is written:
// a cache cap is compared against du, which counts that way.
//
// "0" is honoured as "no cap"; anything unparsable falls back, for the same
// reason duration does.
func size(v string, fallback int64) int64 {
	v = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(v), " ", ""))
	if v == "" {
		return fallback
	}
	shift := 0
	for _, u := range []struct {
		suffix string
		shift  int
	}{{"TIB", 40}, {"GIB", 30}, {"MIB", 20}, {"KIB", 10},
		{"TB", 40}, {"GB", 30}, {"MB", 20}, {"KB", 10},
		{"T", 40}, {"G", 30}, {"M", 20}, {"K", 10}, {"B", 0}} {
		if strings.HasSuffix(v, u.suffix) {
			v, shift = strings.TrimSuffix(v, u.suffix), u.shift
			break
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64>>shift {
		return fallback
	}
	return n << shift
}

// count parses a non-negative integer, falling back to the default.
//
// The same contract as duration: "0" is honoured, and anything unparsable or
// negative falls back, because a typo must not silently lift a limit.
func count(v string, fallback int) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return fallback
	}
	return n
}

// ratio parses a non-negative finite number, with the same rules as count:
// "0" is honoured, and anything unparsable, negative or infinite falls back.
func ratio(v string, fallback float64) float64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return fallback
	}
	return f
}

// duration parses a timeout, falling back to the default.
//
// "0" is honoured as "no bound" rather than treated as unset: an operator who
// typed it meant it. Anything unparsable falls back, because a typo must not
// silently remove a safety net.
func duration(v string, fallback time.Duration) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return fallback
	}
	return d
}

// gibibytes parses a whole number of GiB into bytes, with the same rules as
// duration: "0" disables, anything unparsable falls back.
func gibibytes(v string, fallback uint64) uint64 {
	n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 32)
	if err != nil {
		n = fallback
	}
	return n << 30
}

// truthy accepts the spellings an operator plausibly types. Anything else is
// false, so a typo leaves the safe default in place rather than silently
// enabling a mode.
func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// splitList parses a comma-separated value, dropping empties so a trailing
// comma does not produce a phantom "" key that would match nothing.
func splitList(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ParseRemoteURLs reads KILN_REMOTE_URLS: "<dir>=<url>" entries separated by
// ";" or newlines. The directory is up to the first "=", so a URL may hold
// one. Entries without an absolute directory and a URL are skipped.
func ParseRemoteURLs(v string) map[string]string {
	out := map[string]string{}
	for _, entry := range strings.FieldsFunc(v, func(r rune) bool { return r == ';' || r == '\n' }) {
		dir, url, ok := strings.Cut(strings.TrimSpace(entry), "=")
		dir, url = strings.TrimSpace(dir), strings.TrimSpace(url)
		if !ok || url == "" || !filepath.IsAbs(dir) {
			continue
		}
		out[CanonicalDir(dir)] = url
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// CanonicalDir is dir made absolute, cleaned and with symlinks resolved when
// it exists, so a fleet entry and the directory a tick boots in compare.
func CanonicalDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return filepath.Clean(dir)
}

// SharedUserMarked reports KILN_SHARED_USER=1 without loading the rest of
// the environment: the user's run lock is taken before anything else.
func SharedUserMarked() bool {
	return strings.TrimSpace(os.Getenv("KILN_SHARED_USER")) == "1"
}

package envconfig

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	for _, k := range []string{
		"KILN_DB", "KILN_DRY", "KILN_WARDEN", "KILN_NOX", "KILN_TRUSTED_KEYS",
		"GITHUB_TOKEN", "GH_TOKEN", "GITHUB_REPOSITORY", "KILN_MCP_ALLOW_RUN",
		"KILN_ADDR", "KILN_TOKEN", "KILN_WEBHOOK_SECRET", "KILN_DIR", "KILN_LOG_LEVEL",
	} {
		t.Setenv(k, "")
	}

	env := Load()

	if env.DB != DefaultDB {
		t.Errorf("DB = %q, want %q", env.DB, DefaultDB)
	}
	if env.Warden != DefaultWarden || env.Nox != DefaultNox {
		t.Errorf("binaries = %q/%q, want %q/%q", env.Warden, env.Nox, DefaultWarden, DefaultNox)
	}
	if env.Addr != DefaultAddr {
		t.Errorf("Addr = %q, want %q", env.Addr, DefaultAddr)
	}
	if env.Dry || env.MCPAllowRun {
		t.Error("opt-in modes must default to off")
	}
	if env.TrustedKeys != nil {
		t.Errorf("TrustedKeys = %v, want nil", env.TrustedKeys)
	}
}

func TestTokenFallsBackToGHToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "gh-value")

	if got := Load().Token; got != "gh-value" {
		t.Errorf("Token = %q, want gh-value", got)
	}
}

func TestGitHubTokenWinsOverGHToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "primary")
	t.Setenv("GH_TOKEN", "secondary")

	if got := Load().Token; got != "primary" {
		t.Errorf("Token = %q, want primary", got)
	}
}

func TestTrustedKeysSplit(t *testing.T) {
	t.Setenv("KILN_TRUSTED_KEYS", " aaa , bbb ,, ")

	want := []string{"aaa", "bbb"}
	if got := Load().TrustedKeys; !reflect.DeepEqual(got, want) {
		t.Errorf("TrustedKeys = %v, want %v", got, want)
	}
}

func TestTruthySpellings(t *testing.T) {
	on := []string{"1", "true", "TRUE", "yes", "on"}
	off := []string{"", "0", "false", "no", "off", "maybe"}

	for _, v := range on {
		if !truthy(v) {
			t.Errorf("truthy(%q) = false, want true", v)
		}
	}
	for _, v := range off {
		if truthy(v) {
			t.Errorf("truthy(%q) = true, want false", v)
		}
	}
}

func TestPhaseTimeoutDefaults(t *testing.T) {
	t.Setenv("KILN_PHASE_TIMEOUT", "")

	if got := Load().PhaseTimeout; got != DefaultPhaseTimeout {
		t.Errorf("PhaseTimeout = %v, want %v", got, DefaultPhaseTimeout)
	}
}

func TestPhaseTimeoutIsParsed(t *testing.T) {
	t.Setenv("KILN_PHASE_TIMEOUT", "90m")

	if got := Load().PhaseTimeout; got != 90*time.Minute {
		t.Errorf("PhaseTimeout = %v", got)
	}
}

func TestZeroPhaseTimeoutIsHonoured(t *testing.T) {
	t.Setenv("KILN_PHASE_TIMEOUT", "0")

	// An operator who typed 0 meant "no bound", not "give me the default".
	if got := Load().PhaseTimeout; got != 0 {
		t.Errorf("PhaseTimeout = %v, want 0", got)
	}
}

func TestAnUnparsablePhaseTimeoutKeepsTheSafetyNet(t *testing.T) {
	for _, bad := range []string{"soon", "45", "-5m"} {
		t.Setenv("KILN_PHASE_TIMEOUT", bad)

		// A typo must not silently remove the bound; that is how a watcher
		// ends up wedged with nobody knowing why.
		if got := Load().PhaseTimeout; got != DefaultPhaseTimeout {
			t.Errorf("KILN_PHASE_TIMEOUT=%q gave %v, want the default", bad, got)
		}
	}
}

func TestMaxParallelDefaultsToOneBuildAtATime(t *testing.T) {
	t.Setenv("KILN_MAX_PARALLEL", "")

	if got := Load().MaxParallel; got != 1 || DefaultMaxParallel != 1 {
		t.Errorf("MaxParallel = %d, want 1", got)
	}
}

func TestMaxParallelIsParsed(t *testing.T) {
	t.Setenv("KILN_MAX_PARALLEL", " 3 ")

	if got := Load().MaxParallel; got != 3 {
		t.Errorf("MaxParallel = %d, want 3", got)
	}
}

func TestZeroMaxParallelIsHonouredAsUnlimited(t *testing.T) {
	t.Setenv("KILN_MAX_PARALLEL", "0")

	// An operator who typed 0 meant "no limit", not "give me the default".
	if got := Load().MaxParallel; got != 0 {
		t.Errorf("MaxParallel = %d, want 0", got)
	}
}

func TestSlotDirIsReadFromTheEnvironment(t *testing.T) {
	t.Setenv("KILN_SLOT_DIR", " /srv/kiln/slots ")

	if got := Load().SlotDir; got != "/srv/kiln/slots" {
		t.Errorf("SlotDir = %q", got)
	}
}

func TestAnUnparsableMaxParallelKeepsTheLimit(t *testing.T) {
	for _, bad := range []string{"many", "-2", "1.5"} {
		t.Setenv("KILN_MAX_PARALLEL", bad)

		// A typo must not lift the limit: that is how eight boxes end up
		// building at once again.
		if got := Load().MaxParallel; got != DefaultMaxParallel {
			t.Errorf("KILN_MAX_PARALLEL=%q gave %d, want the default", bad, got)
		}
	}
}

func TestMinFree(t *testing.T) {
	for v, want := range map[string]uint64{
		"":     DefaultMinFreeGB << 30,
		"20":   20 << 30,
		"0":    0, // an operator who typed 0 meant "do not check"
		"lots": DefaultMinFreeGB << 30,
		"-1":   DefaultMinFreeGB << 30,
		"2.5":  DefaultMinFreeGB << 30,
	} {
		t.Setenv("KILN_MIN_FREE_GB", v)
		if got := Load().MinFree; got != want {
			t.Errorf("KILN_MIN_FREE_GB=%q gave %d, want %d", v, got, want)
		}
	}
}

func TestOversubscribedLoad(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  float64
	}{
		{"", DefaultOversubscribedLoad},
		{"0", 0},
		{"2.5", 2.5},
		{" 4 ", 4},
		{"-1", DefaultOversubscribedLoad},
		{"lots", DefaultOversubscribedLoad},
		{"NaN", DefaultOversubscribedLoad},
		{"Inf", DefaultOversubscribedLoad},
	} {
		t.Setenv("KILN_OVERSUBSCRIBED_LOAD", tt.value)
		if got := Load().OversubscribedLoad; got != tt.want {
			t.Errorf("KILN_OVERSUBSCRIBED_LOAD=%q: got %v, want %v", tt.value, got, tt.want)
		}
	}
}

func TestAdmitLoad(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  float64
	}{
		{"", DefaultAdmitLoad},
		{"0", 0},
		{"1.5", 1.5},
		{"-1", DefaultAdmitLoad},
		{"busy", DefaultAdmitLoad},
		{"NaN", DefaultAdmitLoad},
		{"Inf", DefaultAdmitLoad},
	} {
		t.Setenv("KILN_ADMIT_LOAD", tt.value)
		if got := Load().AdmitLoad; got != tt.want {
			t.Errorf("KILN_ADMIT_LOAD=%q: got %v, want %v", tt.value, got, tt.want)
		}
	}
}

func TestAdmitWait(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  time.Duration
	}{
		{"", DefaultAdmitWait},
		{"0", 0},
		{"2m", 2 * time.Minute},
		{"-1m", DefaultAdmitWait},
		{"soon", DefaultAdmitWait},
	} {
		t.Setenv("KILN_ADMIT_WAIT", tt.value)
		if got := Load().AdmitWait; got != tt.want {
			t.Errorf("KILN_ADMIT_WAIT=%q: got %v, want %v", tt.value, got, tt.want)
		}
	}
}

// The start threshold sits below the inconclusive one: a gate admitted at the
// start threshold has headroom before its result stops counting.
func TestTheDefaultStartThresholdIsBelowTheInconclusiveOne(t *testing.T) {
	if DefaultAdmitLoad >= DefaultOversubscribedLoad {
		t.Errorf("DefaultAdmitLoad %v must be below DefaultOversubscribedLoad %v", DefaultAdmitLoad, DefaultOversubscribedLoad)
	}
}

// KILN_SHARED_USER=1 is the mark `kiln box install --share-user` writes; only
// that exact value turns the user's run lock on.
func TestSharedUserIsOnlyTheExactMark(t *testing.T) {
	for _, c := range []struct {
		value string
		want  bool
	}{{"1", true}, {" 1 ", true}, {"", false}, {"0", false}, {"yes", false}, {"true", false}} {
		t.Setenv("KILN_SHARED_USER", c.value)
		if got := Load().SharedUser; got != c.want {
			t.Errorf("KILN_SHARED_USER=%q: SharedUser = %v, want %v", c.value, got, c.want)
		}
	}
}

// LoadFrom reads a box's unit (#383): its Go cache sits under that unit's
// HOME, not under the HOME of the shell that reads it.
func TestLoadFromPutsTheGoCacheUnderItsOwnHome(t *testing.T) {
	unit := map[string]string{"HOME": "/Users/_kiln-app"}
	env := LoadFrom(func(k string) string { return unit[k] })
	if !strings.HasPrefix(env.GoCache, "/Users/_kiln-app/") {
		t.Errorf("GoCache = %q, want it under the unit's HOME", env.GoCache)
	}
	unit["GOCACHE"] = "/somewhere"
	if env := LoadFrom(func(k string) string { return unit[k] }); env.GoCache != "" {
		t.Errorf("GoCache = %q, want none when the unit sets GOCACHE itself", env.GoCache)
	}
}

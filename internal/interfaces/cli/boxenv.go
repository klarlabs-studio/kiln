package cli

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/toolguard"
)

// carried are the variables `kiln box install` copies from the installing
// shell into the schedule.
//
// A launchd agent or a systemd user unit starts with almost no environment.
// Without these the box signs keyless — on a machine with no OIDC identity
// that is a browser device flow nobody answers — never skips a re-prove, and
// posts as nobody. Every box on the first operator's machine had them written
// into its plist by hand.
//
// An allowlist rather than "everything KILN_": each entry is a setting or a
// reference to a credential, never the credential itself, because the unit is
// a plain-text file. Tokens come from `kiln login` or a GitHub App key file.
// What is left out on purpose, and why, is listed in boxenv_test.go
// (leftOut): every setting envconfig reads is in one of the two.
var carried = []string{
	"KILN_COSIGN_KEY",
	// A keychain account name, not the identity (ADR 0012).
	"KILN_SIGNING_IDENTITY",
	// The public key the box may sign with; public.
	"KILN_SIGNING_KEY_FINGERPRINT",
	"KILN_COSIGN_SIGNING_CONFIG",
	"KILN_COSIGN_TRUSTED_ROOT",
	// The signing key's public half, which proves a tag's release (#374).
	"KILN_COSIGN_PUBLIC_KEY",
	"KILN_TRUSTED_KEYS",
	// Retired signers and their last_signed bound (#323): dropped, nothing
	// a retired key signed would be lent, and nothing would say so.
	"KILN_RETIRED_KEYS",
	"KILN_GITHUB_APP_ID",
	"KILN_GITHUB_APP_INSTALLATION_ID",
	"KILN_GITHUB_APP_KEY_FILE",
	// The remote's URL, which trusted decisions ask (#220); install records
	// the clone's when the shell names none.
	"KILN_REMOTE_URL",
	"KILN_PIPELINE_FROM",
	"KILN_PROOF_KEY",
	"KILN_SAME_TREE",
	"KILN_REATTESTED",
	// How the box shares the machine (#412, #414): red reruns, admission
	// by load, and when a failed gate was the machine's.
	"KILN_RERUN_RED",
	"KILN_ADMIT_LOAD",
	"KILN_ADMIT_WAIT",
	"KILN_OVERSUBSCRIBED_LOAD",
	// The BuildKit image, named with its digest.
	"KILN_BUILDKIT_IMAGE",
	// The box's floor for delivered statements, and their wait (ADR 0022).
	"KILN_STATEMENT_REQUIRE",
	"KILN_STATEMENT_WAIT",
	// The signer of the source summary, as the repository's gate signs (#242).
	"KILN_WARDEN_SIGNER",
	"KILN_WARDEN_SSH_KEY",
	// The filter drivers a checkout may run (#238).
	"KILN_GIT_FILTERS",
	"KILN_WARDEN",
	"KILN_NOX",
	"KILN_GORELEASER",
	"KILN_PHASE_TIMEOUT",
	"KILN_BUILD_CACHE_MAX_AGE",
	"KILN_GOCACHE",
	"KILN_GOCACHE_MAX_SIZE",
	"KILN_GOCACHE_TOTAL_MAX_SIZE",
	"KILN_GOCACHE_MIN_FREE",
	"KILN_MAX_PARALLEL",
	"KILN_SLOT_DIR",
	"KILN_TOOLGUARD_DIR",
	"KILN_GITGUARD_DIR",
	// What a trusted start's sweep without a record does: observe or end.
	"KILN_SWEEP_UNRECORDED",
	"KILN_TOOLGUARD_VENDOR_TEAMS",
	"KILN_MIN_FREE_GB",
	"KILN_LOG_LEVEL",
	// Where docker is, when it is not at the default socket — Docker Desktop
	// on a fresh macOS account, colima, a remote builder.
	"DOCKER_HOST",
	"DOCKER_CONTEXT",
}

// carriedEnv reads the carried variables from this process's environment.
//
// COSIGN_PASSWORD is the one secret-shaped variable with a non-secret value:
// an unencrypted key is used by setting it to the empty string, and unset it
// makes cosign prompt. Only that empty value is carried.
func carriedEnv() map[string]string {
	out := map[string]string{}
	for _, k := range carried {
		if v, ok := os.LookupEnv(k); ok && v != "" && !signingkey.HoldsIdentity(v) {
			out[k] = v
		}
	}
	if v, ok := os.LookupEnv("COSIGN_PASSWORD"); ok && v == "" {
		out["COSIGN_PASSWORD"] = ""
	}
	return out
}

// withheldIdentity names the carried variables install left out because
// their value holds an age identity (ADR 0012, review S-4): the unit is a
// plain-text file. Names only, never the values.
func withheldIdentity() []string {
	var out []string
	for _, k := range carried {
		if v, ok := os.LookupEnv(k); ok && signingkey.HoldsIdentity(v) {
			out = append(out, k)
		}
	}
	return out
}

// withheldPassword reports a non-empty COSIGN_PASSWORD that install will not
// write into a plain-text unit.
func withheldPassword() bool {
	v, ok := os.LookupEnv("COSIGN_PASSWORD")
	return ok && v != ""
}

// plistEnv renders the EnvironmentVariables entries after PATH.
func (a *agent) plistEnv() string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(a.env)) {
		fmt.Fprintf(&b, "<key>%s</key><string>%s</string>", xmlText(k), xmlText(a.env[k]))
	}
	return b.String()
}

// serviceEnv renders one quoted Environment= line per carried variable.
func (a *agent) serviceEnv() string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(a.env)) {
		// % starts a systemd specifier (%h, %u, …); %% is a literal one.
		b.WriteString(systemdEnvironment(k, a.env[k]) + "\n")
	}
	return b.String()
}

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// trustVendorTeams adds Developer ID team IDs to the ones the schedule
// trusts for signed self-updates (#224), keeping any the installing shell
// already carries, each once.
func (a *agent) trustVendorTeams(teams []string) error {
	all, err := toolguard.ParseVendorTeams(a.env["KILN_TOOLGUARD_VENDOR_TEAMS"] + "," + strings.Join(teams, ","))
	if err != nil {
		return err
	}
	slices.Sort(all)
	all = slices.Compact(all)
	if len(all) > 0 {
		a.env["KILN_TOOLGUARD_VENDOR_TEAMS"] = strings.Join(all, ",")
	}
	return nil
}

// teamList is a repeatable flag.
type teamList []string

func (l *teamList) String() string     { return strings.Join(*l, ",") }
func (l *teamList) Set(s string) error { *l = append(*l, s); return nil }

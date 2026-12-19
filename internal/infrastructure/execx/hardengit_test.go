package execx

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// gitConfig decodes the configuration git reads from the environment: the
// count, then each indexed key paired with its value. Asserting on the
// decoded pairs checks what git will actually see, including that each key
// sits beside its own value.
func gitConfig(t *testing.T, env []string) map[string]string {
	t.Helper()
	vars := map[string]string{}
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		vars[name] = value
	}
	count, err := strconv.Atoi(vars["GIT_CONFIG_COUNT"])
	if err != nil {
		t.Fatalf("no usable config count in %v", env)
	}
	out := map[string]string{}
	for i := range count {
		n := strconv.Itoa(i)
		key, ok := vars["GIT_CONFIG_KEY_"+n]
		if !ok {
			t.Fatalf("config entry %d has no key: %v", i, env)
		}
		out[key] = vars["GIT_CONFIG_VALUE_"+n]
	}
	return out
}

// Every subprocess kiln starts, git and the tools that run git themselves
// (warden pushing its notes, goreleaser), sees hooks and fsmonitor disabled
// through the environment, which outranks the repository's own .git/config
// (#141).
func TestHardenGitDisablesHooksAndFsmonitor(t *testing.T) {
	callers := []string{"PATH=/bin"}
	callers = append(callers, configEnv("user.name", "kiln")...)

	env := HardenGit(callers)

	want := map[string]string{"user.name": "kiln", "core.hooksPath": "/dev/null", "core.fsmonitor": "false", "core.useReplaceRefs": "false", "core.commitGraph": "false", "core.multiPackIndex": "false"}
	if got := gitConfig(t, env); !maps.Equal(got, want) {
		t.Errorf("git sees %v, want %v", got, want)
	}
	if !slices.Contains(env, "PATH=/bin") {
		t.Errorf("the rest of the environment was dropped: %v", env)
	}
}

func TestHardenGitOnAnEmptyConfig(t *testing.T) {
	want := map[string]string{"core.hooksPath": "/dev/null", "core.fsmonitor": "false", "core.useReplaceRefs": "false", "core.commitGraph": "false", "core.multiPackIndex": "false"}
	if got := gitConfig(t, HardenGit([]string{"PATH=/bin"})); !maps.Equal(got, want) {
		t.Errorf("git sees %v, want %v", got, want)
	}
}

// configEnv is the environment a caller sets to pass git one setting.
func configEnv(key, value string) []string {
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=" + key, "GIT_CONFIG_VALUE_0=" + value}
}

// #228: replace refs are also off through GIT_NO_REPLACE_OBJECTS, which
// every git honours, whatever its config handling. Grafts are only turned
// off by GIT_GRAFT_FILE: core.useReplaceRefs and GIT_NO_REPLACE_OBJECTS
// leave .git/info/grafts on. An inherited GIT_REPLACE_REF_BASE, or a
// caller's own GIT_GRAFT_FILE or GIT_NO_REPLACE_OBJECTS, does not survive.
func TestHardenGitTurnsOffReplaceRefsAndGrafts(t *testing.T) {
	env := HardenGit([]string{
		"PATH=/bin",
		"GIT_REPLACE_REF_BASE=refs/planted/",
		"GIT_GRAFT_FILE=/tmp/planted-grafts",
		"GIT_NO_REPLACE_OBJECTS=",
	})
	vars := map[string][]string{}
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		vars[name] = append(vars[name], value)
	}
	for name, want := range map[string]string{"GIT_NO_REPLACE_OBJECTS": "1", "GIT_GRAFT_FILE": "/dev/null"} {
		if got := vars[name]; len(got) != 1 || got[0] != want {
			t.Errorf("%s = %q, want exactly %q", name, got, want)
		}
	}
	if got, ok := vars["GIT_REPLACE_REF_BASE"]; ok {
		t.Errorf("GIT_REPLACE_REF_BASE survived: %q", got)
	}
	if !slices.Contains(env, "PATH=/bin") {
		t.Errorf("the rest of the environment was dropped: %v", env)
	}
}

// #241: a run can make the clone a partial clone whose promisor remote runs
// a command of its choosing, and delete an object a trusted run's git
// needs. Lazy fetching is off for every git kiln starts, whatever the
// caller's environment says.
func TestHardenGitTurnsOffLazyFetch(t *testing.T) {
	env := HardenGit([]string{"PATH=/bin", "GIT_NO_LAZY_FETCH=0"})
	var got []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_NO_LAZY_FETCH="); ok {
			got = append(got, v)
		}
	}
	if len(got) != 1 || got[0] != "1" {
		t.Errorf("GIT_NO_LAZY_FETCH = %q, want exactly 1", got)
	}
}

package execx

import (
	"slices"
	"testing"
)

// Every subprocess kiln starts, git and the tools that run git themselves
// (warden pushing its notes, goreleaser), sees hooks and fsmonitor disabled
// through the environment, which outranks the repository's own .git/config
// (#141).
func TestHardenGitDisablesHooksAndFsmonitor(t *testing.T) {
	env := HardenGit([]string{"PATH=/bin", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=kiln"})

	want := []string{
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=kiln",
		"GIT_CONFIG_KEY_1=core.hooksPath", "GIT_CONFIG_VALUE_1=/dev/null",
		"GIT_CONFIG_KEY_2=core.fsmonitor", "GIT_CONFIG_VALUE_2=false",
		"PATH=/bin",
	}
	for _, kv := range want {
		if !slices.Contains(env, kv) {
			t.Errorf("hardened env lacks %s: %v", kv, env)
		}
	}
	if slices.Contains(env, "GIT_CONFIG_COUNT=1") {
		t.Errorf("the old count survived: %v", env)
	}
}

func TestHardenGitOnAnEmptyConfig(t *testing.T) {
	env := HardenGit([]string{"PATH=/bin"})
	for _, kv := range []string{"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/dev/null"} {
		if !slices.Contains(env, kv) {
			t.Errorf("hardened env lacks %s: %v", kv, env)
		}
	}
}

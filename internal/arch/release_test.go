package arch

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestReleaseWorkflowUsesTagPushesAndJobScopedPermissions(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}

	var wf struct {
		On          map[string]map[string][]string `yaml:"on"`
		Permissions map[string]string              `yaml:"permissions"`
		Jobs        map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	push := wf.On["push"]
	if len(wf.On) != 1 || len(push) != 1 || !slices.Equal(push["tags"], []string{"v*"}) {
		t.Errorf("release triggers = %v, want only pushes of v* tags", wf.On)
	}
	if wf.Permissions == nil || len(wf.Permissions) != 0 {
		t.Errorf("workflow permissions = %v, want an explicit empty permissions map", wf.Permissions)
	}
	releasePermissions := map[string]string{"contents": "write", "id-token": "write"}
	if got := wf.Jobs["release"].Permissions; !maps.Equal(got, releasePermissions) {
		t.Errorf("release job permissions = %v, want %v", got, releasePermissions)
	}

	// OIDC changes the test environment by setting ACTIONS_ID_TOKEN_REQUEST_URL.
	// That difference caused the suites for v0.3.0 and v0.3.1 to fail on tags.
	var foundTests bool
	testPermissions := map[string]string{"contents": "read"}
	for name, job := range wf.Jobs {
		if name != "release" {
			for permission, access := range job.Permissions {
				if access == "write" {
					t.Errorf("job %q grants %s: write, want write permissions scoped to the release job", name, permission)
				}
			}
		}
		for _, s := range job.Steps {
			if strings.Contains(s.Run, "go test") {
				foundTests = true
				if !maps.Equal(job.Permissions, testPermissions) {
					t.Errorf("test job %q permissions = %v, want %v", name, job.Permissions, testPermissions)
				}
			}
		}
	}
	if !foundTests {
		t.Fatal("no job in release.yml runs the test suite; a tag can be moved, " +
			"so this is the last check before artifacts exist that anyone will trust")
	}
}

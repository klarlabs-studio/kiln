package provenance

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// #343: kiln counts warden/gate only where the commit's own config turns
// the status on. A config that only extends another is not counted: kiln
// cannot settle it, unlike WardenPostsStatus, which gates on a doubt.
func TestWardenStatusContext(t *testing.T) {
	for _, tc := range []struct {
		name, file, body string
		wantContext      string
		wantOn           bool
	}{
		{"no configuration", "", "", "warden/gate", false},
		{"no status block", ".warden.yaml", "hooks:\n  pre-push: [test]\n", "warden/gate", false},
		{"status enabled", ".warden.yaml", "status:\n  enabled: true\n", "warden/gate", true},
		{"status enabled, .yml", ".warden.yml", "status:\n  enabled: true\n", "warden/gate", true},
		{"a context of its own", ".warden.yaml", "status:\n  enabled: true\n  context: gate / warden\n", "gate / warden", true},
		{"status disabled", ".warden.yaml", "status:\n  enabled: false\n", "warden/gate", false},
		{"extends only", ".warden.yaml", "extends: ../base.yaml\n", "warden/gate", false},
		{"extends, enabled here", ".warden.yaml", "extends: ../base.yaml\nstatus:\n  enabled: true\n", "warden/gate", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := gittest.New(t)
			if tc.file != "" {
				repo.Write(tc.file, tc.body)
			}
			sha := repo.Commit("first", "app.txt", "one\n")
			// The commit's configuration counts, not the working tree's.
			repo.Write(".warden.yaml", "status:\n  enabled: true\n  context: worktree\n")

			gotContext, gotOn, err := NewNotes(execx.NewSystem()).WardenStatusContext(t.Context(), repo.Dir, sha)
			if err != nil {
				t.Fatal(err)
			}
			if gotContext != tc.wantContext || gotOn != tc.wantOn {
				t.Errorf("WardenStatusContext = %q, %v; want %q, %v", gotContext, gotOn, tc.wantContext, tc.wantOn)
			}
		})
	}
}

// A config kiln cannot read is an error, which records unknown: never a
// guess either way.
func TestWardenStatusContextReportsAnUnreadableConfig(t *testing.T) {
	t.Run("not yaml", func(t *testing.T) {
		repo := gittest.New(t)
		repo.Write(".warden.yaml", "status: [\n")
		sha := repo.Commit("first", "app.txt", "one\n")
		if _, _, err := NewNotes(execx.NewSystem()).WardenStatusContext(t.Context(), repo.Dir, sha); err == nil {
			t.Error("an unparsable config read as an answer")
		}
	})
	t.Run("substituted", func(t *testing.T) {
		repo := gittest.New(t)
		repo.Write(".warden.yaml", "status:\n  enabled: true\n")
		sha := repo.Commit("first", "app.txt", "one\n")
		repo.Write("evil.yaml", "status:\n  enabled: false\n")
		planted := repo.Git("hash-object", "-w", "evil.yaml")
		repo.Substitute(repo.Git("rev-parse", sha+":.warden.yaml"), planted)
		if got := repo.Git("show", sha+":.warden.yaml"); !strings.Contains(got, "false") {
			t.Fatalf("the plant did not take: %q", got)
		}
		if _, on, err := NewNotes(execx.NewSystem()).WardenStatusContext(t.Context(), repo.Dir, sha); err == nil {
			t.Errorf("a substituted config read as on = %v; want an error", on)
		}
	})
}

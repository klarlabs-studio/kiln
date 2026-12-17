package boot

import (
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

func TestTheRemoteIsPinnedFromTheCloneAtBoot(t *testing.T) {
	for _, tc := range []struct{ url, env, want string }{
		{"git@github.com:klarlabs-studio/kiln.git", "", "https://github.com/klarlabs-studio/kiln.git"},
		{"https://github.com/klarlabs-studio/kiln", "", "https://github.com/klarlabs-studio/kiln.git"},
		{"ssh://git@github.com/klarlabs-studio/kiln.git", "", "https://github.com/klarlabs-studio/kiln.git"},
		// A path that reads like owner/name is not GitHub.
		{"/srv/kiln", "", "/srv/kiln"},
		{"https://gitlab.example/o/r.git", "", "https://gitlab.example/o/r.git"},
		{"", "klarlabs-studio/kiln", "https://github.com/klarlabs-studio/kiln.git"},
	} {
		repo := gittest.New(t)
		if tc.url != "" {
			repo.Git("remote", "add", "origin", tc.url)
		}
		got := pinRemote(t.Context(), execx.NewSystem(), execx.NewSystem(), repo.Dir, "", tc.env)
		if got.URL != tc.want || got.Name != "origin" || got.Err != nil {
			t.Errorf("pin(%q, %q) = %q (%s, %v), want %q", tc.url, tc.env, got.URL, got.Name, got.Err, tc.want)
		}
	}
	repo := gittest.New(t)
	if got := pinRemote(t.Context(), execx.NewSystem(), execx.NewSystem(), repo.Dir, "origin", ""); got.Err == nil {
		t.Errorf("no URL and no GITHUB_REPOSITORY pinned %q", got.URL)
	}
}

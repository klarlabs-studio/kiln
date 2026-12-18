package boot

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// #238: no driver runs in a checkout unless the operator allows LFS, and then
// only the git-lfs kiln pinned, asking the pinned remote. A box that allows
// LFS without git-lfs refuses to boot rather than build pointer files.
func TestCheckoutFiltersAreTheOperatorsAndPinned(t *testing.T) {
	remote := remoteref.Remote{URL: "https://github.com/klarlabs-studio/kiln.git"}
	if f, err := checkoutFilters(envconfig.Env{}, execx.NewFake(), remote); err != nil || f.LFS != "" {
		t.Errorf("no KILN_GIT_FILTERS: %+v, %v; want no driver", f, err)
	}
	f, err := checkoutFilters(envconfig.Env{GitFilters: "lfs"}, execx.NewFake(), remote)
	if err != nil || f.LFS != "/usr/bin/git-lfs" || f.RemoteURL != remote.URL {
		t.Errorf("KILN_GIT_FILTERS=lfs: %+v, %v; want the pinned git-lfs and remote", f, err)
	}
	missing := execx.NewFake()
	missing.Missing = map[string]bool{"git-lfs": true}
	if _, err := checkoutFilters(envconfig.Env{GitFilters: "lfs"}, missing, remote); err == nil || !strings.Contains(err.Error(), "git-lfs") {
		t.Errorf("lfs allowed without git-lfs: %v; want a refusal", err)
	}
	if names := toolNames(envconfig.Env{GitFilters: "lfs"}); !strings.Contains(strings.Join(names, " "), "git-lfs") {
		t.Errorf("git-lfs is not pinned and watched: %v", names)
	}
}

package publish

import (
	"fmt"
	"runtime"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/freshcache"
)

// freshGoBuild says whether a publish's Go build cache is fresh too. On
// macOS, yes. On Linux the release keeps kiln's trusted Go build cache,
// which runs without secrets cannot write there; making it fresh as well
// is the owner's choice (ADR 0019).
var freshGoBuild = runtime.GOOS == "darwin"

// freshCaches is the publish's own set of empty caches, under parent (the
// system's temporary directory when empty). A publish that cannot have one
// fails: it never builds from the caches earlier runs wrote.
func freshCaches(parent string) (*freshcache.Set, error) {
	set, err := freshcache.New(parent)
	if err != nil {
		return nil, fmt.Errorf("publish: the build's fresh caches: %w", err)
	}
	set.GoBuild = freshGoBuild
	return set, nil
}

// closeFresh removes the set, saying so when it cannot.
func closeFresh(set *freshcache.Set, log ports.Logger) {
	if err := set.Close(); err != nil && log != nil {
		log.Warn("could not remove a publish's fresh caches", "dir", set.Root, "err", err)
	}
}

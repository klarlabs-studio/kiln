package cli

import (
	"context"
	"path/filepath"
	"strconv"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/gocache"
)

// checkGoCaches shows the total of every Go build cache kiln claimed under
// the box's base, and the free space on its volume (#367). A cache of
// another base (KILN_GOCACHE set per box) is not part of this total.
func (r *doctorReport) checkGoCaches(ctx context.Context, env envconfig.Env) {
	if env.GoCache == "" {
		return
	}
	base := filepath.Dir(env.GoCache)
	total, caches, err := gocache.BaseUsage(ctx, base)
	if err != nil {
		r.note("the go build caches under %s cannot be measured: %v", base, err)
		return
	}
	free, err := gocache.FreeSpace(base)
	if err != nil {
		r.note("the free space under %s cannot be read: %v", base, err)
		return
	}
	r.reportGoCaches(env, total, caches, free)
}

func (r *doctorReport) reportGoCaches(env envconfig.Env, total int64, caches int, free int64) {
	over := env.GoCacheTotalMaxSize > 0 && total > env.GoCacheTotalMaxSize
	low := env.GoCacheMinFree > 0 && free < env.GoCacheMinFree
	if over {
		r.warn("go build caches: %s in %d caches, over the total cap %s; the next tick trims them",
			gib(total), caches, gib(env.GoCacheTotalMaxSize))
	}
	if low {
		r.warn("go build caches: %s in %d caches; %s free, under the floor %s: ticks trim them down to entries "+
			"under an hour", gib(total), caches, gib(free), gib(env.GoCacheMinFree))
	}
	if !over && !low {
		r.ok("go build caches: %s in %d caches (total cap %s); %s free (floor %s)",
			gib(total), caches, gib(env.GoCacheTotalMaxSize), gib(free), gib(env.GoCacheMinFree))
	}
}

// gib is a size in GiB with one decimal.
func gib(n int64) string {
	return formatGiB(float64(n) / (1 << 30))
}

func formatGiB(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) + " GiB" }

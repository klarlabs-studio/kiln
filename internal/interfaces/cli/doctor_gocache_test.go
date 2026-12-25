package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
)

// #367: doctor shows the total across the base's caches and the free
// space, and warns when the total is over its cap or the disk under the
// floor.
func TestDoctorShowsTheGoCacheTotalAndFreeSpace(t *testing.T) {
	env := envconfig.Env{GoCacheTotalMaxSize: 16 << 30, GoCacheMinFree: 10 << 30}
	for _, tc := range []struct {
		name        string
		total, free int64
		level, line string
	}{
		{"within", 4 << 30, 50 << 30, "ok", "go build caches: 4.0 GiB in 6 caches (total cap 16.0 GiB); 50.0 GiB free (floor 10.0 GiB)"},
		{"over the cap", 20 << 30, 50 << 30, "warn", "go build caches: 20.0 GiB in 6 caches, over the total cap 16.0 GiB"},
		{"under the floor", 4 << 30, 6 << 30, "warn", "6.0 GiB free, under the floor 10.0 GiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r doctorReport
			r.reportGoCaches(env, tc.total, 6, tc.free)
			if !reportHas(r.String(), tc.level, tc.line) {
				t.Errorf("no %q line with %q:\n%s", tc.level, tc.line, r.String())
			}
		})
	}
}

// Over the cap and under the floor at once: both are said.
func TestDoctorSaysBothWhenOverTheCapAndUnderTheFloor(t *testing.T) {
	var r doctorReport
	r.reportGoCaches(envconfig.Env{GoCacheTotalMaxSize: 16 << 30, GoCacheMinFree: 10 << 30}, 20<<30, 6, 6<<30)
	for _, want := range []string{"over the total cap 16.0 GiB", "6.0 GiB free, under the floor 10.0 GiB"} {
		if !reportHas(r.String(), "warn", want) {
			t.Errorf("doctor does not say %q:\n%s", want, r.String())
		}
	}
}

// The line is there for a box that publishes nothing too.
func TestDoctorShowsTheGoCachesForABoxThatPublishesNothing(t *testing.T) {
	repo := repoWith(t, "")
	t.Chdir(repo.Dir)
	t.Setenv("KILN_GOCACHE", filepath.Join(t.TempDir(), "go-build"))
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "go build caches:") {
		t.Errorf("doctor shows no go build cache line for a box that publishes nothing:\n%s", out)
	}
}

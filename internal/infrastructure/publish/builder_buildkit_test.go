//go:build unix

package publish

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// markerDockerfile reports what an earlier build left in a cache mount, then
// leaves a harmless marker there itself. N reruns the step without
// --no-cache.
const markerDockerfile = `FROM busybox:1.37
ARG N=1
RUN --mount=type=cache,target=/c,id=kiln-acceptance-marker sh -c 'echo "MARKER-SEEN: $(cat /c/marker 2>/dev/null || echo none) $N"; echo harmless > /c/marker'
`

var markerSeen = regexp.MustCompile(`(?m)^#[0-9]+ [0-9.]+ MARKER-SEEN: ([a-z]+)`)

// The acceptance test, on a real BuildKit (KILN_TEST_BUILDKIT=1; it pulls
// moby/buildkit and busybox): an earlier build on another builder leaves a
// marker in a cache mount, and a build on a publish's own builder does not
// see it. The control shows the check can see a marker at all. Both builders
// are removed; the default builder is never used.
func TestAPublishBuildDoesNotSeeAnEarlierBuildsCacheMount(t *testing.T) {
	if os.Getenv("KILN_TEST_BUILDKIT") != "1" {
		t.Skip("set KILN_TEST_BUILDKIT=1 to run against a real BuildKit")
	}
	r := execx.NewSystem()
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte(markerDockerfile), 0o600); err != nil {
		t.Fatal(err)
	}
	build := func(builder, n string) string {
		t.Helper()
		res, err := r.Run(t.Context(), execx.Cmd{Name: "docker", Args: []string{
			"buildx", "build", "--builder", builder, "--progress=plain", "--build-arg", "N=" + n, ctxDir}})
		if err != nil {
			t.Fatalf("build on %s: %v\n%s", builder, err, res.Stderr)
		}
		m := markerSeen.FindStringSubmatch(res.Stderr + res.Stdout)
		if m == nil {
			t.Fatalf("build on %s printed no marker line:\n%s", builder, res.Stderr)
		}
		return m[1]
	}

	earlier := "kiln-acceptance-earlier-" + strconv.Itoa(os.Getpid())
	if _, err := r.Run(t.Context(), execx.Cmd{Name: "docker", Args: []string{
		"buildx", "create", "--driver", "docker-container", "--name", earlier, "--bootstrap"}}); err != nil {
		t.Fatal(err)
	}
	// Not t.Context(): it is cancelled before cleanups run.
	t.Cleanup(func() {
		_, _ = r.Run(context.Background(), execx.Cmd{Name: "docker", Args: []string{"buildx", "rm", earlier}})
	})
	build(earlier, "1")
	if got := build(earlier, "2"); got != "harmless" {
		t.Fatalf("control: the earlier builder's second build saw %q, want the marker: the check sees nothing", got)
	}

	own, err := openBuilder(t.Context(), r, "docker", obs.Discard(), false, builderOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := build(own.name, "3"); got != "none" {
		t.Errorf("a publish's own builder saw %q from an earlier build's cache mount, want none", got)
	}
	own.Close()
	res, err := r.Run(t.Context(), execx.Cmd{Name: "docker", Args: []string{"buildx", "ls", "--format", "{{.Name}}"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, own.name) {
		t.Errorf("the publish's builder %s outlived it", own.name)
	}
}

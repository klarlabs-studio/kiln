package config

import (
	"slices"
	"strings"
	"testing"
)

const diffBase = `
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove, publish]
  tag: [prove, publish]
prove: {from: warden}
publish:
  - kind: image
    image: ghcr.io/example/api
    tags: [sha, latest]
  - kind: image
    image: ghcr.io/example/migrate
    tags: [sha, latest]
    dockerfile: Dockerfile.migrate
tasks:
  e2e:
    on: [push]
    run: make e2e
watch:
  ref: main
`

func parseDiff(t *testing.T, body string) Pipeline {
	t.Helper()
	p, err := Parse(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return p
}

// The comparison names what differs between the checkout's plan and the
// commit's, entry by entry, and nothing when they agree. The watch block
// is the box's either way, so it is never a difference.
func TestPlanDifferencesNameWhatDiffers(t *testing.T) {
	base := parseDiff(t, diffBase)
	for _, tc := range []struct {
		name   string
		commit string
		want   []string
	}{
		{"same plan", diffBase, nil},
		{"only the watch block", strings.Replace(diffBase, "ref: main", "ref: trunk", 1), nil},
		{"an image the commit no longer has", strings.Replace(diffBase, `  - kind: image
    image: ghcr.io/example/migrate
    tags: [sha, latest]
    dockerfile: Dockerfile.migrate
`, "", 1), []string{"publish: image ghcr.io/example/migrate only in the checkout's plan"}},
		{"an image built another way", strings.Replace(diffBase, "dockerfile: Dockerfile.migrate", "dockerfile: build/migrate.Dockerfile", 1),
			[]string{"publish: image ghcr.io/example/migrate differs"}},
		{"an image only the commit has", strings.Replace(diffBase, "tasks:", `  - kind: image
    image: ghcr.io/example/worker
    tags: [sha, latest]
tasks:`, 1), []string{"publish: image ghcr.io/example/worker only in the commit's plan"}},
		{"a task changed", strings.Replace(diffBase, "run: make e2e", "run: make e2e-all", 1), []string{"tasks.e2e differs"}},
		{"the events", strings.Replace(diffBase, "tag: [prove, publish]", "tag: [prove]", 1), []string{"on differs"}},
		{"the gate", strings.Replace(diffBase, "prove: {from: warden}", "prove: {from: warden, nox: true}", 1), []string{"prove differs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PlanDifferences(base, parseDiff(t, tc.commit))
			if !slices.Equal(got, tc.want) {
				t.Errorf("PlanDifferences = %q, want %q", got, tc.want)
			}
		})
	}
}

package config

import (
	"reflect"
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
		// publishAll goes in the governing plan's order and stops at the
		// first failure: the same images in another order are another
		// release (#374 review).
		{"the images in another order", strings.Replace(strings.Replace(diffBase, `  - kind: image
    image: ghcr.io/example/api
    tags: [sha, latest]
`, "", 1), "tasks:", `  - kind: image
    image: ghcr.io/example/api
    tags: [sha, latest]
tasks:`, 1), []string{"publish: the order differs (the checkout's plan: image ghcr.io/example/api, " +
			"image ghcr.io/example/migrate; the commit's: image ghcr.io/example/migrate, image ghcr.io/example/api)"}},
		{"an image added first, the others in order", strings.Replace(diffBase, "publish:\n", `publish:
  - kind: image
    image: ghcr.io/example/worker
    tags: [sha, latest]
`, 1), []string{"publish: image ghcr.io/example/worker only in the commit's plan"}},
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

// Every field of Pipeline but Watch is compared (#374): one set apart in
// the commit's plan is named as a difference, so a field added to Pipeline
// and not to PlanDifferences fails here, not by building a tag with a plan
// nobody compared. Watch is the box's and never a difference.
func TestPlanDifferencesCompareEveryFieldButWatch(t *testing.T) {
	typ := reflect.TypeFor[Pipeline]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		var commit Pipeline
		if !setApart(reflect.ValueOf(&commit).Elem().Field(i)) {
			t.Errorf("Pipeline.%s: the test cannot set it apart; teach setApart its type", field.Name)
			continue
		}
		diffs := PlanDifferences(Pipeline{}, commit)
		switch {
		case field.Name == "Watch" && len(diffs) > 0:
			t.Errorf("Pipeline.Watch is the box's, yet it is named: %q", diffs)
		case field.Name != "Watch" && len(diffs) == 0:
			t.Errorf("Pipeline.%s differs, and PlanDifferences does not compare it", field.Name)
		}
	}
}

// setApart gives v a value other than its zero value, in its first field
// that takes one.
func setApart(v reflect.Value) bool {
	if !v.CanSet() {
		return false
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		key := reflect.New(v.Type().Key()).Elem()
		if !setApart(key) {
			return false
		}
		m.SetMapIndex(key, reflect.New(v.Type().Elem()).Elem())
		v.Set(m)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
	case reflect.Struct:
		for i := range v.NumField() {
			if setApart(v.Field(i)) {
				return true
			}
		}
		return false
	default:
		return false
	}
	return true
}

package config

import (
	"fmt"
	"reflect"
	"sort"
)

// PlanDifferences names what differs between the box checkout's plan and a
// commit's (#374): each publish entry, task and service by its name, the
// other sections as a whole. It is empty when the two agree. The watch
// block is the box's whichever file governs a run, so it is never a
// difference.
func PlanDifferences(checkout, commit Pipeline) []string {
	var out []string
	section := func(name string, a, b any) {
		if !reflect.DeepEqual(a, b) {
			out = append(out, name+" differs")
		}
	}
	section("apiVersion", checkout.APIVersion, commit.APIVersion)
	section("kind", checkout.Kind, commit.Kind)
	section("on", checkout.On, commit.On)
	section("prove", checkout.Prove, commit.Prove)
	out = append(out, entries("publish: ", artifactsByName(checkout.Publish), artifactsByName(commit.Publish))...)
	out = append(out, entries("tasks.", checkout.Tasks, commit.Tasks)...)
	out = append(out, entries("services.", checkout.Services, commit.Services)...)
	return out
}

// entries compares two named sets: what only one plan has, and what both
// have but differently, in name order.
func entries[V any](prefix string, checkout, commit map[string]V) []string {
	names := make([]string, 0, len(checkout)+len(commit))
	for name := range checkout {
		names = append(names, name)
	}
	for name := range commit {
		if _, ok := checkout[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var out []string
	for _, name := range names {
		a, inCheckout := checkout[name]
		b, inCommit := commit[name]
		switch {
		case !inCommit:
			out = append(out, prefix+name+" only in the checkout's plan")
		case !inCheckout:
			out = append(out, prefix+name+" only in the commit's plan")
		case !reflect.DeepEqual(a, b):
			out = append(out, prefix+name+" differs")
		}
	}
	return out
}

// artifactsByName keys publish entries by what they publish: an image by
// its name, binaries by their position among binaries, and a repeat of
// either by its occurrence.
func artifactsByName(list []Artifact) map[string]Artifact {
	byName := make(map[string]Artifact, len(list))
	seen := map[string]int{}
	for _, a := range list {
		name := string(a.Kind)
		if a.Kind == KindImage {
			name += " " + a.Image
		}
		seen[name]++
		if seen[name] > 1 || a.Kind != KindImage {
			name = fmt.Sprintf("%s #%d", name, seen[name])
		}
		byName[name] = a
	}
	return byName
}

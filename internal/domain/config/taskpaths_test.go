package config

import (
	"strings"
	"testing"
)

const pathsPlan = `
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
prove: {from: warden}
tasks:
  db-integration:
    on: [push, pull_request]
    run: make db-test
    paths: [%s]
`

// #400: a task may name the paths whose change it is about.
func TestATaskNamesItsPaths(t *testing.T) {
	p := parse(t, strings.Replace(pathsPlan, "%s", `"db/**", "go.mod"`, 1))
	got := p.Tasks["db-integration"].Paths
	if len(got) != 2 || got[0] != "db/**" || got[1] != "go.mod" {
		t.Errorf("paths = %q", got)
	}
}

func TestTaskPathsThatCouldNeverMatchAsMeantAreRefused(t *testing.T) {
	for name, doc := range map[string]string{
		"an empty list":    strings.Replace(pathsPlan, "%s", ``, 1),
		"an absolute path": strings.Replace(pathsPlan, "%s", `"/etc/**"`, 1),
		"a way up":         strings.Replace(pathsPlan, "%s", `"../x/**"`, 1),
		"a broken glob":    strings.Replace(pathsPlan, "%s", `"db/["`, 1),
		"only on tags": strings.Replace(strings.Replace(pathsPlan, "%s", `"db/**"`, 1),
			"on: [push, pull_request]", "on: [tag]", 1),
		"only scheduled": strings.Replace(strings.Replace(pathsPlan, "%s", `"db/**"`, 1),
			"on: [push, pull_request]", "on: [schedule]\n    every: 24h", 1),
	} {
		t.Run(name, func(t *testing.T) {
			err := parseErr(t, doc)
			if !strings.Contains(err.Error(), "tasks.db-integration.paths") {
				t.Errorf("error %q does not name the field", err)
			}
		})
	}
}

// The definition a pass is remembered by: anything that can change what
// the task does or when it runs changes it.
func TestATaskDefinitionChangesWithTheTask(t *testing.T) {
	base := Task{On: []string{"push"}, Run: "make db-test", Paths: []string{"db/**"}}
	same := Task{On: []string{"push"}, Run: "make db-test", Paths: []string{"db/**"}}
	if base.Definition() != same.Definition() || base.Definition() == "" {
		t.Fatalf("equal tasks differ: %q %q", base.Definition(), same.Definition())
	}
	changed := []Task{
		{On: []string{"push"}, Run: "make db-test2", Paths: []string{"db/**"}},
		{On: []string{"push"}, Run: "make db-test", Paths: []string{"db/**", "go.mod"}},
		{On: []string{"push"}, Run: "make db-test", Paths: []string{"db/**"}, Workdir: "sub"},
		{On: []string{"push"}, Run: "make db-test", Paths: []string{"db/**"}, AllowFailure: true},
	}
	for i, c := range changed {
		if c.Definition() == base.Definition() {
			t.Errorf("change %d keeps the definition", i)
		}
	}
}

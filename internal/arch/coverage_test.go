package arch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// trustCritical are the packages that implement kiln's trust model, one per
// boundary of docs/threat-model.md. Each has a coverage floor CI enforces
// (audit L5, from #66): a fix to one of them that drops its tests fails the
// build instead of the next review.
var trustCritical = []string{
	"domain/isolation",       // the isolation matrix
	"domain/write",           // proposals stay under kiln/*
	"domain/policy",          // what a verification policy requires
	"domain/forge",           // pull request refs
	"application/engine",     // phases, policy, publish decisions
	"boot",                   // claims, fork resolution
	"infrastructure/execx",   // scrub, git hardening, Landlock
	"infrastructure/prove",   // the gate, materialized dependencies
	"infrastructure/task",    // tasks and proposals
	"infrastructure/gocache", // trusted and untrusted caches
	"infrastructure/worktree",
	"infrastructure/github", // webhook signatures, App tokens
	"infrastructure/publish",
	"infrastructure/attest",
	"infrastructure/provenance",
	"infrastructure/verify",
	"infrastructure/policyfile",
	"infrastructure/toolguard",  // binaries planted on PATH (#167)
	"infrastructure/sopsage",    // decrypts repository signing keys (ADR 0012)
	"infrastructure/signingkey", // the age identity, the key, fd 3 (ADR 0012)
	"infrastructure/cosignkey",  // makes and opens cosign keys in memory (ADR 0012)
	"infrastructure/remoteref",  // what the remote says a ref is (#220)
	"interfaces/daemon",         // kilnd
	"interfaces/mcpsrv",         // MCP
}

type coverctlConfig struct {
	Policy struct {
		Domains []struct {
			Name  string   `yaml:"name"`
			Match []string `yaml:"match"`
			Min   float64  `yaml:"min"`
		} `yaml:"domains"`
	} `yaml:"policy"`
}

func TestEveryTrustCriticalPackageHasACoverageFloor(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".coverctl.yaml"))
	if err != nil {
		t.Fatalf("no .coverctl.yaml: %v", err)
	}
	var cfg coverctlConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	floor := map[string]float64{}
	for _, d := range cfg.Policy.Domains {
		for _, m := range d.Match {
			floor[strings.TrimPrefix(m, "./internal/")] = d.Min
		}
	}
	for _, pkg := range trustCritical {
		if floor[pkg] <= 0 {
			t.Errorf("internal/%s has no coverage floor in .coverctl.yaml", pkg)
		}
		if _, err := os.Stat(filepath.Join("..", pkg)); err != nil {
			t.Errorf("trustCritical names internal/%s, which does not exist", pkg)
		}
	}
}

// A floor nothing enforces is a comment. The shared CI bar runs
// `coverctl check` only with coverage: true.
func TestCIEnforcesTheCoverageFloors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Uses string         `yaml:"uses"`
			With map[string]any `yaml:"with"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	ci, ok := wf.Jobs["ci"]
	if !ok || !strings.Contains(ci.Uses, "go-ci.yml") {
		t.Fatal("ci.yml has no job using the shared go-ci workflow")
	}
	if ci.With["coverage"] != true {
		t.Errorf("ci.yml: coverage is %v; the floors are only enforced with coverage: true", ci.With["coverage"])
	}
}

// The pre-push gate checks the same floors, for the packages a push touches
// (#316): a push the gate passes must not fail CI on coverage. It takes them
// from its one test run, and no other step runs the tests again (#386).
func TestThePrePushGateChecksTheCoverageFloors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".warden.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Commands map[string]string `yaml:"commands"`
		Steps    struct {
			PrePush []string `yaml:"pre_push"`
		} `yaml:"steps"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	runs := 0
	for _, step := range cfg.Steps.PrePush {
		c := cfg.Commands[step]
		if strings.Contains(c, "go test") || strings.Contains(c, "internal/tools/coverfloor") {
			runs++
			if c != "go run ./internal/tools/coverfloor -all-tests" {
				t.Errorf(".warden.yaml: pre_push step %s runs the tests as %q, not as the one run "+
					"that also measures the floors (go run ./internal/tools/coverfloor -all-tests)", step, c)
			}
		}
	}
	if runs != 1 {
		t.Errorf(".warden.yaml: %d pre_push steps run the tests, want exactly one (steps %q)", runs, cfg.Steps.PrePush)
	}
}

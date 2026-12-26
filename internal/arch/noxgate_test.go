package arch

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The local pre-push gate runs nox the way CI does, so both give the
// same answer: the same nox release, checked against the same sha256, the
// same two commands, over the committed tree, against the same baseline.
// Fingerprints and rules change between nox releases, so a local pass on
// another version would prove little. The pin lives in one place, the inputs
// ci.yml hands the shared workflow, and the gate script reads it from there.

const noxGateScript = "scripts/nox-gate.sh"

type ciCaller struct {
	Jobs map[string]struct {
		Uses string         `yaml:"uses"`
		With map[string]any `yaml:"with"`
	} `yaml:"jobs"`
}

type noxPin struct{ version, sha256 string }

func readCINoxPin(t *testing.T) noxPin {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf ciCaller
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	job, ok := wf.Jobs["ci"]
	if !ok {
		t.Fatal("ci.yml has no ci job")
	}
	version, _ := job.With["nox-version"].(string)
	sum, _ := job.With["nox-sha256"].(string)
	return noxPin{version: version, sha256: sum}
}

func TestCIPinsNoxExplicitly(t *testing.T) {
	pin := readCINoxPin(t)
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(pin.version) {
		t.Errorf("ci.yml must pass nox-version (no leading v) to the shared workflow, got %q", pin.version)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(pin.sha256) {
		t.Errorf("ci.yml must pass nox-sha256 to the shared workflow, got %q", pin.sha256)
	}
}

func TestNoxGateReadsCIsPin(t *testing.T) {
	want := readCINoxPin(t)
	cmd := exec.Command("bash", noxGateScript, "--print-pin")
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s --print-pin: %v", noxGateScript, err)
	}
	got := strings.Fields(string(out))
	if len(got) != 2 || got[0] != want.version || got[1] != want.sha256 {
		t.Fatalf("gate pin = %q, want %q %q from ci.yml", got, want.version, want.sha256)
	}
}

func TestNoxGateRunsCIsCommands(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", noxGateScript))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for _, must := range []string{
		// The release archive CI installs, checked the way CI checks it.
		"nox_${version}_linux_amd64.tar.gz",
		"sha256",
		// The committed tree, which is what CI's checkout scans.
		"git archive",
		// CI's two commands.
		"nox scan . -format json",
		"nox ci-gate --input",
		"--baseline .nox/baseline.json",
		// Off linux/amd64 the same linux binary runs in a container, pinned
		// by digest (darwin builds of some nox releases cannot run).
		"--platform linux/amd64",
	} {
		if !strings.Contains(script, must) {
			t.Errorf("%s must contain %q", noxGateScript, must)
		}
	}
	if v := regexp.MustCompile(`\d+\.\d+\.\d+`).FindString(script); v != "" {
		t.Errorf("%s must not pin a nox version of its own (found %s); it reads ci.yml's", noxGateScript, v)
	}
	for _, line := range strings.Split(script, "\n") {
		if regexp.MustCompile(`[0-9a-f]{64}`).MatchString(line) && !strings.Contains(line, "NOX_GATE_IMAGE=") {
			t.Errorf("%s must not pin a checksum of its own; it reads ci.yml's: %s", noxGateScript, strings.TrimSpace(line))
		}
	}
	image := regexp.MustCompile(`(?m)^\s*readonly\s+NOX_GATE_IMAGE="([^"]+)"`).FindStringSubmatch(script)
	if image == nil || !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(image[1]) {
		t.Errorf("%s must pin its container image by digest, got %v", noxGateScript, image)
	}
}

func TestPrePushRunsTheNoxGate(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".warden.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Commands map[string]string   `yaml:"commands"`
		Steps    map[string][]string `yaml:"steps"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Commands["nox"]; got != "bash "+noxGateScript {
		t.Errorf(".warden.yaml commands.nox = %q, want %q", got, "bash "+noxGateScript)
	}
	if !slices.Contains(cfg.Steps["pre_push"], "nox") {
		t.Errorf(".warden.yaml pre_push = %v, must include nox", cfg.Steps["pre_push"])
	}
}

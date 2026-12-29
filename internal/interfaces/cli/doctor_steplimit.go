package cli

import (
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// stepLimit is how long a gate step allows itself.
type stepLimit struct {
	step  string
	limit time.Duration
}

// stepsOverPhase names the pre-push steps of a .warden.yaml that allow
// themselves longer than phase, the time kiln gives the whole gate (#424):
// kiln ends the gate first, and the run ends without a verdict. A step's
// limit is warden's timeouts: entry for it or a --timeout flag in its
// command, whichever is shorter, since that one ends the step. A step with
// neither, an unreadable file and a phase of zero (unbounded) give nothing.
// Only the file itself: what an extends: brings in is not read.
func stepsOverPhase(raw []byte, phase time.Duration) []stepLimit {
	if phase <= 0 {
		return nil
	}
	var cfg struct {
		Commands map[string]string   `yaml:"commands"`
		Timeouts map[string]string   `yaml:"timeouts"`
		Steps    map[string][]string `yaml:"steps"`
	}
	if yaml.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	steps := slices.Clone(cfg.Steps["pre_push"])
	slices.Sort(steps)
	var over []stepLimit
	for _, step := range slices.Compact(steps) {
		limit := shorter(flagTimeout(cfg.Commands[step]), positiveDuration(cfg.Timeouts[step]))
		if limit > phase {
			over = append(over, stepLimit{step: step, limit: limit})
		}
	}
	return over
}

// flagTimeout is the duration a command gives its own --timeout or
// -timeout flag (golangci-lint's, go test's), zero without one.
func flagTimeout(command string) time.Duration {
	words := strings.Fields(command)
	for i, w := range words {
		name, value, hasValue := strings.Cut(w, "=")
		if name != "--timeout" && name != "-timeout" {
			continue
		}
		if !hasValue {
			if i+1 == len(words) {
				return 0
			}
			value = words[i+1]
		}
		// The shell takes the quotes off a quoted duration: so does this.
		return positiveDuration(strings.Trim(value, `'"`))
	}
	return 0
}

// positiveDuration parses a Go duration, zero for none, "0" or a bad one.
func positiveDuration(s string) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil || d < 0 {
		return 0
	}
	return d
}

// shorter is the shorter of two limits, where zero is no limit.
func shorter(a, b time.Duration) time.Duration {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

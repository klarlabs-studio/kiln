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
// -timeout flag (golangci-lint's, go test's), zero without one, or when
// it is not one simple command.
func flagTimeout(command string) time.Duration {
	// A YAML block keeps its last newline: no second command.
	words, ok := shellWords(strings.TrimSpace(command))
	if !ok {
		return 0
	}
	// The last one given counts, as go test and golangci-lint read flags.
	var limit time.Duration
	for i, w := range words {
		name, value, hasValue := strings.Cut(w, "=")
		if name != "--timeout" && name != "-timeout" {
			continue
		}
		if !hasValue {
			if i+1 == len(words) {
				break
			}
			value = words[i+1]
		}
		limit = positiveDuration(value)
	}
	return limit
}

// shellWords splits one simple command into the words a POSIX shell passes
// on, with its quotes and backslashes taken off; no expansion. ok is false
// for a quote never closed, and for a command of several (; & | or a
// newline outside quotes, but for a redirection such as 2>&1): a flag of one of them does
// not bound the others.
func shellWords(s string) (words []string, ok bool) {
	var w strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ', '\t':
			if inWord {
				words, inWord = append(words, w.String()), false
				w.Reset()
			}
			continue
		case '\\':
			switch {
			case i+1 == len(s):
			case s[i+1] == '\n': // a line continued: the shell takes both off
				i++
				continue
			default:
				i++
				w.WriteByte(s[i])
			}
		case '#':
			if !inWord { // a comment, to the end of the line, which ends the command
				if strings.IndexByte(s[i:], '\n') >= 0 {
					return nil, false
				}
				return words, true
			}
			w.WriteByte(c)
		case ';', '|', '\n':
			return nil, false
		case '&':
			if i == 0 || (s[i-1] != '>' && s[i-1] != '<') {
				return nil, false
			}
			w.WriteByte(c)
		case '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, false
			}
			w.WriteString(s[i+1 : i+1+end])
			i += 1 + end
		case '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				// In double quotes a backslash escapes only these, and
				// takes a line continuation off as well.
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\\\"$`\n", s[i+1]) >= 0 {
					i++
					if s[i] == '\n' {
						continue
					}
				}
				w.WriteByte(s[i])
			}
			if i == len(s) {
				return nil, false
			}
		default:
			w.WriteByte(c)
		}
		inWord = true
	}
	if inWord {
		words = append(words, w.String())
	}
	return words, true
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

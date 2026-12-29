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
// kiln can cut such a step off before its own limit, and the run then ends
// without a verdict. A step's limit is warden's timeouts: entry for it,
// which ends the step. Without one (or with "0", warden's no limit), a
// --timeout flag in its command is the least the step allows itself: it
// bounds one tool, or for go test each package, never the whole step. A
// step with neither, an unreadable file and a phase of zero (unbounded)
// give nothing. Only the file itself: what an extends: brings in is not read.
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
		limit := positiveDuration(cfg.Timeouts[step])
		if limit == 0 {
			limit = flagTimeout(cfg.Commands[step])
		}
		if limit > phase {
			over = append(over, stepLimit{step: step, limit: limit})
		}
	}
	return over
}

// flagTimeout is the longest duration a --timeout or -timeout flag
// (golangci-lint's, go test's) gives a command of the step, zero without
// one. In each command the last one counts, as those tools read flags, and
// none after a -- that ends the options.
func flagTimeout(step string) time.Duration {
	commands, ok := shellCommands(step)
	if !ok {
		return 0
	}
	var longest time.Duration
	for _, words := range commands {
		var limit time.Duration
		for i, w := range words {
			if w == "--" {
				break
			}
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
		longest = max(longest, limit)
	}
	return longest
}

// shellCommands splits a step into its simple commands, each the words a
// POSIX shell passes on, with quotes and backslashes taken off; no
// expansion. ; & | and a newline end a command, a comment runs to the end
// of its line, and a redirection's target (> file, 2>&1) is no word of
// the command. ok is false for a quote never closed.
func shellCommands(s string) (commands [][]string, ok bool) {
	var (
		words    []string
		w        strings.Builder
		inWord   bool
		redirect bool // the next word is a redirection's target
	)
	endWord := func() {
		if inWord {
			if !redirect {
				words = append(words, w.String())
			}
			redirect = false
		}
		w.Reset()
		inWord = false
	}
	endCommand := func() {
		endWord()
		if len(words) > 0 {
			commands = append(commands, words)
		}
		words, redirect = nil, false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ', '\t':
			endWord()
			continue
		case ';', '|', '&', '\n':
			endCommand()
			continue
		case '<', '>':
			// A file descriptor before it (2>) is no word either.
			if inWord && strings.Trim(w.String(), "0123456789") == "" {
				inWord = false
				w.Reset()
			}
			endWord()
			redirect = true
			if i+1 < len(s) && s[i+1] == '&' { // 2>&1: the target follows
				i++
			}
			continue
		case '#':
			if !inWord {
				for i+1 < len(s) && s[i+1] != '\n' {
					i++
				}
				continue
			}
			w.WriteByte(c)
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
	endCommand()
	return commands, true
}

// positiveDuration parses a Go duration, zero for none, "0" or a bad one.
func positiveDuration(s string) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil || d < 0 {
		return 0
	}
	return d
}

package cli

import (
	"path"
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

// flagTimeout is the longest duration golangci-lint's --timeout or go
// test's -timeout gives a command of the step, zero without one. Only
// those two tools' flags: in another program's arguments the same text is
// data kiln cannot tell from an option. In each command the last one
// counts, as the tools read flags, and none after a -- or go test's -args.
func flagTimeout(step string) time.Duration {
	commands, ok := shellCommands(step)
	if !ok {
		return 0
	}
	var longest time.Duration
	for _, words := range commands {
		var limit time.Duration
		start := timeoutTool(words)
		for i := start; start >= 0 && i < len(words); i++ {
			if words[i] == "--" || words[i] == "-args" || words[i] == "--args" {
				break
			}
			name, value, hasValue := strings.Cut(words[i], "=")
			if !slices.Contains(timeoutFlags, name) {
				continue
			}
			if !hasValue {
				if i+1 == len(words) {
					break
				}
				value = words[i+1]
			}
			// A value that is no duration is another option's, such as
			// -run's: it leaves the limit as it was.
			if d := positiveDuration(value); d > 0 {
				limit = d
			}
		}
		longest = max(longest, limit)
	}
	return longest
}

// timeoutFlags are the names golangci-lint and go test read a timeout by.
var timeoutFlags = []string{"--timeout", "-timeout", "-test.timeout", "--test.timeout"}

// timeoutTool is where golangci-lint's or go test's flags start in a
// command's words, or -1. The tool must be the command itself: behind only
// variables (GOMAXPROCS=2), and wrappers that run their arguments (nice -n
// 15, timeout 2h) with their options and numbers. Anywhere else, as
// another program's arguments, the words are its data.
func timeoutTool(words []string) int {
	for i, w := range words {
		switch base := path.Base(w); {
		case base == "golangci-lint":
			return i + 1
		case base == "go":
			if i+1 < len(words) && words[i+1] == "test" {
				return i + 2
			}
			return -1
		case slices.Contains(wrappers, base), strings.HasPrefix(w, "-"), isAssignment(w), isCount(w):
		default:
			return -1
		}
	}
	return -1
}

// wrappers are commands that run the command their arguments name.
var wrappers = []string{"env", "nice", "nohup", "time", "timeout", "command", "exec", "caffeinate", "ionice", "taskset", "stdbuf"}

// isAssignment is a word that sets a variable for the command (NAME=value).
func isAssignment(w string) bool {
	name, _, ok := strings.Cut(w, "=")
	return ok && name != "" && strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// isCount is a wrapper's numeric argument: 15, 3600, 2h.
func isCount(w string) bool {
	return w != "" && (strings.Trim(w, "0123456789") == "" || positiveDuration(w) > 0)
}

// shellCommands splits a step into its simple commands, each the words a
// POSIX shell passes on, with quotes and backslashes taken off; no
// expansion. ; & | and a newline end a command, a comment runs to the end
// of its line, and a redirection's target (> file, 2>&1) is no word of
// the command. ok is false for a quote never closed and a here-document.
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
			if c == '<' && i+1 < len(s) && s[i+1] == '<' {
				// A here-document: its lines are data, not commands, and
				// where they end is past this reading.
				return nil, false
			}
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

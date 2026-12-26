// Command readmeexample checks the README's first example against what it
// really prints (#388): the weekly README workflow runs the example's
// commands, as written, on a clean runner and compares the output.
//
//	readmeexample commands README.md        print the example's commands
//	readmeexample compare README.md out.txt  exit 1 unless out.txt shows
//	                                         every output line the README shows
//
// The example is the first bash block under "## Start here", and the output
// the README shows is the plain block right after it. The real output must
// contain each shown line, in order; "…" in a shown line stands for any text,
// and lines the README leaves out are allowed.
package main

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const section = "## Start here"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "readmeexample:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: readmeexample commands README.md | compare README.md out.txt")
	}
	body, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	cmds, want, err := example(string(body))
	if err != nil {
		return err
	}
	switch {
	case args[0] == "commands":
		fmt.Print(cmds)
		return nil
	case args[0] == "compare" && len(args) == 3:
		out, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		if missing := compare(want, string(out)); len(missing) > 0 {
			return fmt.Errorf("the README's first example no longer prints what the README shows; missing, in order:\n  %s\n\nreal output:\n%s",
				strings.Join(missing, "\n  "), out)
		}
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}

// example is the first example's commands and the output lines the README
// shows for them.
func example(readme string) (string, []string, error) {
	at := strings.Index(readme, "\n"+section)
	if at < 0 {
		return "", nil, fmt.Errorf("no %q section", section)
	}
	rest := readme[at:]
	if next := strings.Index(rest[1:], "\n## "); next >= 0 {
		rest = rest[:next+1]
	}
	cmds, rest, ok := block(rest, "```bash\n")
	if !ok {
		return "", nil, errors.New("no bash block in the example")
	}
	shown, _, ok := block(rest, "```\n")
	if !ok {
		return "", nil, errors.New("no output block after the example")
	}
	var want []string
	for _, l := range strings.Split(shown, "\n") {
		if strings.TrimSpace(l) != "" {
			want = append(want, strings.TrimRight(l, " "))
		}
	}
	if len(want) == 0 {
		return "", nil, errors.New("the output block is empty")
	}
	return cmds, want, nil
}

// block is the text of the first fenced block opened by fence, and what
// follows it.
func block(s, fence string) (string, string, bool) {
	start := strings.Index(s, fence)
	if start < 0 {
		return "", "", false
	}
	body := s[start+len(fence):]
	end := strings.Index(body, "```")
	if end < 0 {
		return "", "", false
	}
	return body[:end], body[end+3:], true
}

// compare is the shown lines the output lacks: each must match a later line
// of the output than the one before it.
func compare(want []string, out string) []string {
	lines := strings.Split(out, "\n")
	i := 0
	for n, w := range want {
		re := pattern(w)
		for i < len(lines) && !re.MatchString(strings.TrimRight(lines[i], " ")) {
			i++
		}
		if i == len(lines) {
			return want[n:]
		}
		i++
	}
	return nil
}

// pattern matches a shown line, "…" standing for any text, the spaces
// written around it included ("require one …" matches "require one, or …").
func pattern(shown string) *regexp.Regexp {
	parts := strings.Split(shown, "…")
	for i, p := range parts {
		if i > 0 {
			p = strings.TrimLeft(p, " ")
		}
		if i < len(parts)-1 {
			p = strings.TrimRight(p, " ")
		}
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile("^" + strings.Join(parts, ".*") + "$")
}

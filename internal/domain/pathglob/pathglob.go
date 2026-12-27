// Package pathglob matches repository paths against a task's path globs
// (#400): slash-separated, relative to the repository's root, each segment a
// path.Match pattern, and a segment of its own "**" for any number of
// segments, none included, except at the end, where it stands for at least
// one: db/** is everything under db.
package pathglob

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// Match reports whether name, a repository path, matches pattern. A
// pattern Validate refuses matches nothing it was meant to.
func Match(pattern, name string) bool {
	return match(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func match(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			rest := pat[1:]
			if len(rest) == 0 {
				// db/** is what is under db, never db itself.
				return len(name) > 0
			}
			for i := 0; i <= len(name); i++ {
				if match(rest, name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], name[0])
		if err != nil || !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// Validate refuses a pattern Match would never read as meant: empty,
// absolute, with an empty, "." or ".." segment, "**" inside a segment, or a
// segment path.Match cannot read.
func Validate(pattern string) error {
	if pattern == "" {
		return errors.New("an empty pattern")
	}
	if strings.HasPrefix(pattern, "/") {
		return fmt.Errorf("%q is absolute: paths are relative to the repository's root", pattern)
	}
	for _, seg := range strings.Split(pattern, "/") {
		switch {
		case seg == "" || seg == "." || seg == "..":
			return fmt.Errorf("%q has an empty, . or .. segment", pattern)
		case seg != "**" && strings.Contains(seg, "**"):
			return fmt.Errorf("%q: ** stands for whole segments only, as in db/**", pattern)
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("%q: %w", pattern, err)
		}
	}
	return nil
}

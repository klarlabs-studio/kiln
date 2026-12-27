package pathglob

import "testing"

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"db/**", "db/migrations/001.sql", true},
		{"db/**", "db/schema.sql", true},
		{"db/**", "db", false},
		{"db/**", "dbx/a.sql", false},
		{"db/**", "docs/db/a.sql", false},
		{"**/*.sql", "a.sql", true},
		{"**/*.sql", "db/m/a.sql", true},
		{"**/*.sql", "db/m/a.go", false},
		{"go.mod", "go.mod", true},
		{"go.mod", "sub/go.mod", false},
		{"*.go", "main.go", true},
		{"*.go", "cmd/main.go", false},
		{"e2e/**/fixtures/*", "e2e/a/b/fixtures/x.json", true},
		{"e2e/**/fixtures/*", "e2e/fixtures/x.json", true},
		{"e2e/**/fixtures/*", "e2e/fixtures/sub/x.json", false},
		{"cmd/?/main.go", "cmd/a/main.go", true},
		{"[ab].txt", "a.txt", true},
		{"[ab].txt", "c.txt", false},
	}
	for _, c := range cases {
		if got := Match(c.pattern, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, bad := range []string{"", "/abs/**", "../up/**", "a/../b", "db/a**", "[", "db//a", "./db/**"} {
		if err := Validate(bad); err == nil {
			t.Errorf("Validate(%q) = nil, want an error", bad)
		}
	}
	for _, good := range []string{"db/**", "**/*.sql", "go.mod", "e2e/**/fixtures/*", "[ab].txt"} {
		if err := Validate(good); err != nil {
			t.Errorf("Validate(%q) = %v", good, err)
		}
	}
}

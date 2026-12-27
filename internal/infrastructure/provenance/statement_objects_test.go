package provenance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// vectorRepo is the repository the producer's vectors name.
const vectorRepo = "https://git.example/project.git"

// plant writes from's stored bytes under id's name in repo's object store,
// the way a run that can write the clone could: git reads id and gets
// from's content.
func plant(t *testing.T, repo *gittest.Repo, id, from string) {
	t.Helper()
	loose := func(id string) string { return filepath.Join(repo.Dir, ".git", "objects", id[:2], id[2:]) }
	body, err := os.ReadFile(loose(from))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose(id), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loose(id), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The commit's tree is read from the commit's own bytes, checked against
// its id: a commit object planted under the id gives no tree.
func TestTheTreeIsTakenFromTheCommitsCheckedBytes(t *testing.T) {
	key, priv := statementKey(7)
	repo, first, head, _ := statementRepo(t)
	firstTree := strings.TrimSpace(repo.Git("rev-parse", first+"^{tree}"))
	// A statement about head, naming first's tree, and first's bytes
	// under head's id: git would say head has first's tree.
	note := attach(t, repo, head, statementFor(t, head, firstTree, priv, nil))
	plant(t, repo, head, first)
	s := (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{key}, Minimum: []string{"test"},
		Now: vectorNow, Repository: vectorRepo}).For(nil)
	got := s.VerifyNote(t.Context(), repo.Dir, head, note, trustingPolicy)
	if got.Decision != ports.DecisionUnjudged || !strings.Contains(got.Reason, "substituted") {
		t.Errorf("a planted commit object: %+v, want unjudged as substituted", got)
	}
}

// A retired key covers the commit only by history read from checked
// bytes: a planted object that makes the commit look like an ancestor of
// the key's last signed commit covers nothing.
func TestARetiredKeysCoverIsReadFromCheckedHistory(t *testing.T) {
	current, _ := statementKey(2)
	old, privOld := statementKey(9)
	repo, first, head, tree := statementRepo(t)
	note := attach(t, repo, head, statementFor(t, head, tree, privOld, nil))
	// A commit whose parent is head, planted under first's id: git would
	// say head is an ancestor of first, the key's last signed commit.
	fake := strings.TrimSpace(repo.Git("commit-tree", tree, "-p", head, "-m", "planted"))
	plant(t, repo, first, fake)
	s := (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{current},
		RetiredKeys: []string{keyFingerprint(old) + "@" + first}, Minimum: []string{"test"},
		Now: vectorNow, Repository: vectorRepo}).For(nil)
	if got := s.VerifyNote(t.Context(), repo.Dir, head, note, trustingPolicy); got.Skip() {
		t.Errorf("covered through a planted history: %+v", got)
	}
}

// One retired key whose history can't be told leaves a statement another
// retired key signed outside its bound refused for its signer: only the
// signer's own history can make it undecided.
func TestAnotherRetiredKeysUnknownHistoryLeavesARefusal(t *testing.T) {
	current, _ := statementKey(2)
	old, privOld := statementKey(9)
	other, _ := statementKey(5)
	repo, first, head, tree := statementRepo(t)
	note := attach(t, repo, head, statementFor(t, head, tree, privOld, nil))
	missing := strings.Repeat("ab", 20)
	s := (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{current},
		RetiredKeys: []string{keyFingerprint(old) + "@" + first, keyFingerprint(other) + "@" + missing},
		Minimum:     []string{"test"}, Now: vectorNow, Repository: vectorRepo}).For(nil)
	got := s.VerifyNote(t.Context(), repo.Dir, head, note, trustingPolicy)
	if got.Decision != ports.DecisionReprove || !strings.Contains(got.Reason, "retired-signer") {
		t.Errorf("got %+v, want refused for its retired signer", got)
	}
}

// A statement must name the box's repository, compared by host and path:
// the host without case, the path exactly but for a trailing .git or
// slash; user, scheme and the ports 22 and 443 don't count. A form kiln
// can't take apart is undecided, never a match.
func TestAStatementMustNameTheBoxsRepository(t *testing.T) {
	key, priv := statementKey(7)
	repo, _, head, tree := statementRepo(t)
	for name, c := range map[string]struct {
		box    string
		stated any // nil: the statement names no repository
		want   ports.Decision
	}{
		"the same URL":                          {vectorRepo, vectorRepo, ports.DecisionSkipped},
		"an ssh URL, not taken apart":           {"ssh://git@git.example:22/project", vectorRepo, ports.DecisionUnjudged},
		"scp form, host in capitals, a slash":   {"git@GIT.Example:project.git/", vectorRepo, ports.DecisionSkipped},
		"https with a user and port 443":        {"https://kiln@git.example:443/project", vectorRepo, ports.DecisionSkipped},
		"another repository":                    {vectorRepo, "https://git.example/fork.git", ports.DecisionReprove},
		"the path in other case":                {vectorRepo, "https://git.example/Project.git", ports.DecisionReprove},
		"another port":                          {vectorRepo, "https://git.example:8443/project.git", ports.DecisionReprove},
		"no repository named":                   {vectorRepo, nil, ports.DecisionReprove},
		"an empty repository":                   {vectorRepo, "", ports.DecisionReprove},
		"a stated form kiln can't take apart":   {vectorRepo, "project", ports.DecisionUnjudged},
		"the box names no remote":               {"", vectorRepo, ports.DecisionUnjudged},
		"the box's remote can't be taken apart": {"/srv/git/project.git", vectorRepo, ports.DecisionUnjudged},
	} {
		t.Run(name, func(t *testing.T) {
			stmt := statementFor(t, head, tree, priv, func(st map[string]any) {
				p := st["predicate"].(map[string]any)
				if c.stated == nil {
					delete(p, "repository")
					return
				}
				p["repository"] = c.stated
			})
			note := attach(t, repo, head, stmt)
			s := (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{key}, Minimum: []string{"test"},
				Now: vectorNow, Repository: c.box}).For(nil)
			got := s.VerifyNote(t.Context(), repo.Dir, head, note, trustingPolicy)
			if got.Decision != c.want {
				t.Fatalf("got %+v, want %s", got, c.want)
			}
			if c.want == ports.DecisionReprove && c.stated != "" && !strings.Contains(got.Reason, "repository") {
				t.Errorf("refused for %q, want the repository named", got.Reason)
			}
		})
	}
}

// A box remote URL that can't be taken apart is named by the setting that
// holds it, never by its value: it may carry a password.
func TestAnUnusableRemoteURLIsNamedByItsSettingOnly(t *testing.T) {
	key, priv := statementKey(7)
	repo, _, head, tree := statementRepo(t)
	note := attach(t, repo, head, statementFor(t, head, tree, priv, nil))
	s := (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{key}, Minimum: []string{"test"}, Now: vectorNow,
		Repository: "https://kiln:made-up-s3cret@git.example/project.git?x=1", RepositoryFrom: "KILN_REMOTE_URL"}).For(nil)
	got := s.VerifyNote(t.Context(), repo.Dir, head, note, trustingPolicy)
	if got.Decision != ports.DecisionUnjudged {
		t.Fatalf("got %+v, want unjudged", got)
	}
	if strings.Contains(got.Reason, "made-up-s3cret") || strings.Contains(got.Reason, "kiln:") {
		t.Errorf("the reason carries the URL: %q", got.Reason)
	}
	if !strings.Contains(got.Reason, "KILN_REMOTE_URL") {
		t.Errorf("the reason %q does not name the setting", got.Reason)
	}
}

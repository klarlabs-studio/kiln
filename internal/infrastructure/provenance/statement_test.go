package provenance

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// statementKey is a test signer, from a fixed seed.
func statementKey(seed byte) (string, ed25519.PrivateKey) {
	s := make([]byte, ed25519.SeedSize)
	for i := range s {
		s[i] = seed
	}
	priv := ed25519.NewKeyFromSeed(s)
	return base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)), priv
}

func keyFingerprint(key string) string {
	raw, _ := base64.StdEncoding.DecodeString(key)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// statementFor is the producer's accepted shared vector, made a statement
// about commit and tree of a real repository and signed by priv. change
// edits the statement before it is signed.
func statementFor(t *testing.T, commit, tree string, priv ed25519.PrivateKey, change func(map[string]any)) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "proofstatement", "testdata", "statement-v2", "accept-plain.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ Note string }
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	var env struct{ Payload string }
	if err := json.Unmarshal([]byte(v.Note), &env); err != nil {
		t.Fatal(err)
	}
	body, _ := base64.StdEncoding.DecodeString(env.Payload)
	var st map[string]any
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	st["subject"].([]any)[0].(map[string]any)["digest"].(map[string]any)["gitCommit"] = commit
	p := st["predicate"].(map[string]any)
	p["tree"] = tree
	p["signer"].(map[string]any)["publicKey"] = base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	if change != nil {
		change(st)
	}
	payload, _ := json.Marshal(st)
	const typ = "application/vnd.in-toto+json"
	pae := []byte("DSSEv1 " + strconv.Itoa(len(typ)) + " " + typ + " " + strconv.Itoa(len(payload)) + " " + string(payload))
	out, _ := json.Marshal(map[string]any{
		"payloadType": typ,
		"payload":     base64.StdEncoding.EncodeToString(payload),
		"signatures":  []map[string]string{{"sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, pae))}},
	})
	return string(out)
}

// statementRepo is a repository with two commits: the first, the second
// and its tree.
func statementRepo(t *testing.T) (*gittest.Repo, string, string, string) {
	t.Helper()
	repo := gittest.New(t)
	first := repo.Commit("first", "a.txt", "a\n")
	head := repo.Commit("second", "b.txt", "b\n")
	return repo, first, head, strings.TrimSpace(repo.Git("rev-parse", head+"^{tree}"))
}

func attach(t *testing.T, repo *gittest.Repo, commit, note string) string {
	t.Helper()
	repo.Git("notes", "--ref="+NotesRef, "add", "-f", "-m", note, commit)
	return strings.TrimSpace(repo.Git("notes", "--ref="+NotesRef, "list", commit))
}

var trustingPolicy = isolation.Policy{Skip: true}

// The vector's clock: its statement finished at 12:00 on 2027-01-01.
func vectorNow() time.Time { return time.Date(2027, 1, 1, 12, 10, 0, 0, time.UTC) }

// ADR 0022 step 2: the box checks a commit's delivered statement itself,
// with kiln's reader and no warden program: the exact note object, the
// tree git gives the commit, the pinned keys, and every required step,
// executed.
func TestTheBoxChecksACommitsStatementItself(t *testing.T) {
	key, priv := statementKey(7)
	other, _ := statementKey(8)
	repo, first, head, tree := statementRepo(t)
	checker := func(keys, require []string) *Statement {
		return (&Statement{Runner: execx.NewSystem(), TrustedKeys: keys, Minimum: []string{"lint"}, Now: vectorNow, Repository: vectorRepo}).For(require)
	}

	note := attach(t, repo, head, statementFor(t, head, tree, priv, nil))
	cases := []struct {
		name    string
		s       *Statement
		policy  isolation.Policy
		want    ports.Decision
		because string
	}{
		{"pinned key, steps executed", checker([]string{key}, []string{"test"}), trustingPolicy, ports.DecisionSkipped, ""},
		{"pinned by fingerprint", checker([]string{keyFingerprint(key)}, []string{"test"}), trustingPolicy, ports.DecisionSkipped, ""},
		{"another key pinned", checker([]string{other}, []string{"test"}), trustingPolicy, ports.DecisionReprove, "signer"},
		// The box's own settings: it could not judge, never a refusal.
		{"no key pinned", checker(nil, []string{"test"}), trustingPolicy, ports.DecisionUnjudged, "KILN_TRUSTED_KEYS"},
		{"a required step that was skipped", checker([]string{key}, []string{"review"}), trustingPolicy, ports.DecisionReprove, "required-step"},
		{"a box minimum the statement lacks", (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{key}, Minimum: []string{"vet"}, Now: vectorNow, Repository: vectorRepo}).For([]string{"test"}), trustingPolicy, ports.DecisionReprove, "required-step"},
		{"a fork", checker([]string{key}, []string{"test"}), isolation.Policy{}, ports.DecisionForbidden, ""},
		{"no box minimum", (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{key}, Now: vectorNow, Repository: vectorRepo}).For([]string{"test"}), trustingPolicy, ports.DecisionUnjudged, "KILN_STATEMENT_REQUIRE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.s.VerifyNote(t.Context(), repo.Dir, head, note, c.policy)
			if got.Decision != c.want || !strings.Contains(got.Reason, c.because) {
				t.Errorf("got %+v, want %s because %q", got, c.want, c.because)
			}
			if v := c.s.Verify(t.Context(), repo.Dir, head, c.policy); v.Decision != got.Decision {
				t.Errorf("Verify, reading the box's note itself: %+v, VerifyNote %+v", v, got)
			}
		})
	}

	t.Run("a statement about another tree", func(t *testing.T) {
		wrong := attach(t, repo, first, statementFor(t, first, tree, priv, nil))
		got := checker([]string{key}, []string{"test"}).VerifyNote(t.Context(), repo.Dir, first, wrong, trustingPolicy)
		if got.Decision != ports.DecisionReprove || !strings.Contains(got.Reason, "tree") {
			t.Errorf("got %+v, want refused for its tree", got)
		}
	})

	t.Run("no statement at all", func(t *testing.T) {
		bare := gittest.New(t)
		c := bare.Commit("only", "c.txt", "c\n")
		got := checker([]string{key}, []string{"test"}).Verify(t.Context(), bare.Dir, c, trustingPolicy)
		if got.Decision != ports.DecisionReprove || !strings.Contains(got.Reason, "no statement") {
			t.Errorf("got %+v, want no statement", got)
		}
	})
}

// A retired key pinned as KILN_RETIRED_KEYS names it, fingerprint@last
// signed commit, vouches for that commit and its ancestors only, as git's
// history says.
func TestARetiredKeyVouchesUpToItsLastSignedCommit(t *testing.T) {
	current, _ := statementKey(7)
	old, privOld := statementKey(9)
	repo, first, head, tree := statementRepo(t)
	note := attach(t, repo, head, statementFor(t, head, tree, privOld, nil))
	check := func(retired string) ports.ProvenanceResult {
		s := &Statement{Runner: execx.NewSystem(), TrustedKeys: []string{current}, RetiredKeys: []string{retired},
			Minimum: []string{"test"}, Now: vectorNow, Repository: vectorRepo}
		return s.For(nil).VerifyNote(t.Context(), repo.Dir, head, note, trustingPolicy)
	}
	if got := check(keyFingerprint(old) + "@" + head); !got.Skip() {
		t.Errorf("last signed is the commit: %+v, want it to vouch", got)
	}
	if got := check(keyFingerprint(old) + "@" + first); got.Skip() || !strings.Contains(got.Reason, "retired-signer") {
		t.Errorf("last signed is an ancestor: %+v, want refused as a retired signer", got)
	}
	if got := check("SHA256:abc@" + head); got.Skip() {
		t.Errorf("an SSH fingerprint vouched for an ed25519 statement: %+v", got)
	}
}

// A required step a statement shows cached, not executed, does not count:
// the box asks what ran for this commit.
func TestARequiredStepThatWasCachedDoesNotCount(t *testing.T) {
	key, priv := statementKey(7)
	repo, _, head, tree := statementRepo(t)
	note := attach(t, repo, head, statementFor(t, head, tree, priv, func(st map[string]any) {
		for _, s := range st["predicate"].(map[string]any)["steps"].([]any) {
			if step := s.(map[string]any); step["name"] == "test" {
				step["outcome"] = "cached"
			}
		}
	}))
	s := (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{key}, Minimum: []string{"test"}, Now: vectorNow, Repository: vectorRepo}).For(nil)
	if got := s.VerifyNote(t.Context(), repo.Dir, head, note, trustingPolicy); got.Skip() || !strings.Contains(got.Reason, "required-step") {
		t.Errorf("a cached required step: %+v, want refused as a required step", got)
	}
}

// git doesn't check an object's hash when it reads it: a loose file under
// the note's id holding another note's bytes is refused, never judged as
// that note.
func TestASubstitutedNoteObjectIsRefused(t *testing.T) {
	key, priv := statementKey(7)
	repo, first, head, tree := statementRepo(t)
	good := attach(t, repo, head, statementFor(t, head, tree, priv, nil))
	other := attach(t, repo, first, statementFor(t, first, strings.TrimSpace(repo.Git("rev-parse", first+"^{tree}")), priv, nil))
	loose := func(id string) string { return filepath.Join(repo.Dir, ".git", "objects", id[:2], id[2:]) }
	body, err := os.ReadFile(loose(good))
	if err != nil {
		t.Fatal(err)
	}
	// other's id now holds good's bytes: a valid statement about head.
	if err := os.Chmod(loose(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loose(other), body, 0o600); err != nil {
		t.Fatal(err)
	}
	s := (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{key}, Minimum: []string{"test"}, Now: vectorNow, Repository: vectorRepo}).For(nil)
	// The box's object store holds other bytes under the remote's id: the
	// box's fault, which no note the commit's author pushes can repair.
	got := s.VerifyNote(t.Context(), repo.Dir, head, other, trustingPolicy)
	if got.Decision != ports.DecisionUnjudged || !strings.Contains(got.Reason, "substituted") {
		t.Errorf("a substituted object: %+v, want unjudged", got)
	}
}

// What the box could not judge is its own fault, never a refusal of the
// commit: a note it can't read, a commit it doesn't hold, a retired key's
// history git can't answer (#402 review).
func TestWhatTheBoxCannotJudgeIsNoRefusal(t *testing.T) {
	key, priv := statementKey(7)
	current, _ := statementKey(2)
	_, privOld := statementKey(9)
	repo, _, head, tree := statementRepo(t)
	note := attach(t, repo, head, statementFor(t, head, tree, priv, nil))
	byOld := statementFor(t, head, tree, privOld, nil)
	checker := func(trusted string, retired ...string) *Statement {
		return (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{trusted}, RetiredKeys: retired,
			Minimum: []string{"test"}, Now: vectorNow, Repository: vectorRepo}).For(nil)
	}
	missing := strings.Repeat("ab", 20)
	oldFP := keyFingerprint(base64.StdEncoding.EncodeToString(privOld.Public().(ed25519.PublicKey)))

	for name, c := range map[string]struct {
		s         *Statement
		sha, note string
		attachOld bool
	}{
		"a note the box does not hold":             {checker(key), head, missing, false},
		"a commit the box does not hold":           {checker(key), missing, note, false},
		"a retired key's history git can't answer": {checker(current, oldFP+"@"+missing), head, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			n := c.note
			if c.attachOld {
				n = attach(t, repo, head, byOld)
			}
			got := c.s.VerifyNote(t.Context(), repo.Dir, c.sha, n, trustingPolicy)
			if got.Decision != ports.DecisionUnjudged {
				t.Errorf("got %+v, want unjudged", got)
			}
		})
	}
}

// A statement whose run ends in the future is refused for now, and asked
// again by then: never refused for good.
func TestAStatementFromTheFutureIsAskedAgain(t *testing.T) {
	key, priv := statementKey(7)
	repo, _, head, tree := statementRepo(t)
	finished := vectorNow().Add(3 * time.Hour)
	note := attach(t, repo, head, statementFor(t, head, tree, priv, func(st map[string]any) {
		p := st["predicate"].(map[string]any)
		p["finishedAt"] = finished.Format(time.RFC3339)
	}))
	s := (&Statement{Runner: execx.NewSystem(), TrustedKeys: []string{key}, Minimum: []string{"test"}, Now: vectorNow, Repository: vectorRepo}).For(nil)
	got := s.VerifyNote(t.Context(), repo.Dir, head, note, trustingPolicy)
	// The first moment it can count: the run's end less the skew the
	// checker allows. Absolute, so a box whose clock is corrected still
	// meets it; named, so a person sees why it waits.
	countsFrom := finished.Add(-5 * time.Minute)
	if got.Decision != ports.DecisionNotYet || !got.RetryAt.Equal(countsFrom) ||
		!strings.Contains(got.Reason, countsFrom.UTC().Format(time.RFC3339)) {
		t.Errorf("got %+v, want not yet until %s, named", got, countsFrom)
	}
}

// The box's fingerprint changes with its keys, retired keys and minimum,
// not with their order, and holds no key.
func TestTheBoxsFingerprint(t *testing.T) {
	key, _ := statementKey(7)
	other, _ := statementKey(8)
	fp := func(trusted, retired, minimum []string) string {
		return (&Statement{TrustedKeys: trusted, RetiredKeys: retired, Minimum: minimum}).Fingerprint()
	}
	base := fp([]string{key, other}, []string{"abcdabcdabcdabcd@" + strings.Repeat("c", 40)}, []string{"lint", "test"})
	if base == "" || strings.Contains(base, key) || strings.Contains(base, "abcdabcd") {
		t.Fatalf("fingerprint %q", base)
	}
	if fp([]string{other, key}, []string{"abcdabcdabcdabcd@" + strings.Repeat("c", 40)}, []string{"test", "lint"}) != base {
		t.Error("the order changed the fingerprint")
	}
	for name, got := range map[string]string{
		"keys":         fp([]string{key}, []string{"abcdabcdabcdabcd@" + strings.Repeat("c", 40)}, []string{"lint", "test"}),
		"retired keys": fp([]string{key, other}, nil, []string{"lint", "test"}),
		"minimum":      fp([]string{key, other}, []string{"abcdabcdabcdabcd@" + strings.Repeat("c", 40)}, []string{"lint"}),
		"repository": (&Statement{TrustedKeys: []string{key, other},
			RetiredKeys: []string{"abcdabcdabcdabcd@" + strings.Repeat("c", 40)}, Minimum: []string{"lint", "test"},
			Repository: vectorRepo}).Fingerprint(),
	} {
		if got == base {
			t.Errorf("other %s, same fingerprint", name)
		}
	}
}

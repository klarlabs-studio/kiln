package cli

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/gittest"
)

// signedStatement is the producer's accepted shared vector, made a
// statement about the repository's HEAD, signed now by priv.
func signedStatement(t *testing.T, raw []byte, repo *gittest.Repo, priv ed25519.PrivateKey) string {
	t.Helper()
	var v struct{ Note string }
	var env struct{ Payload string }
	var st map[string]any
	if json.Unmarshal(raw, &v) != nil || json.Unmarshal([]byte(v.Note), &env) != nil {
		t.Fatal("the shared vector does not read")
	}
	body, _ := base64.StdEncoding.DecodeString(env.Payload)
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(repo.Git("rev-parse", "HEAD"))
	st["subject"].([]any)[0].(map[string]any)["digest"].(map[string]any)["gitCommit"] = head
	p := st["predicate"].(map[string]any)
	p["tree"] = strings.TrimSpace(repo.Git("rev-parse", "HEAD^{tree}"))
	p["signer"].(map[string]any)["publicKey"] = base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	now := time.Now().UTC()
	p["startedAt"] = now.Add(-2 * time.Minute).Format(time.RFC3339)
	p["finishedAt"] = now.Add(-time.Minute).Format(time.RFC3339)
	payload, _ := json.Marshal(st)
	const typ = "application/vnd.in-toto+json"
	pae := "DSSEv1 " + strconv.Itoa(len(typ)) + " " + typ + " " + strconv.Itoa(len(payload)) + " " + string(payload)
	out, _ := json.Marshal(map[string]any{
		"payloadType": typ,
		"payload":     base64.StdEncoding.EncodeToString(payload),
		"signatures":  []map[string]string{{"sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(pae)))}},
	})
	return string(out)
}

// ADR 0022 step 2, end to end: a box whose plan says from: statement builds
// a commit from its signed statement with no warden program at all, and a
// commit without one is not built.
func TestABoxBuildsFromAStatementWithoutWarden(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	key := base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	// Read before a subtest moves into its repository.
	vector, err := os.ReadFile(filepath.Join("..", "..", "infrastructure", "proofstatement", "testdata", "statement-v2", "accept-plain.json"))
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		note bool
		ok   bool
	}{
		"its statement is there": {note: true, ok: true},
		"no statement yet":       {note: false, ok: false},
	} {
		t.Run(name, func(t *testing.T) {
			repo := repoWith(t, statementPipeline)
			// No warden program at all: every call to one fails.
			t.Setenv("KILN_WARDEN", filepath.Join(t.TempDir(), "no-warden"))
			t.Setenv("KILN_TRUSTED_KEYS", key)
			t.Setenv("KILN_STATEMENT_REQUIRE", "lint")
			// The box's own remote, as the operator names it: the repository
			// the statement must name (the producer's vector names this one).
			t.Setenv("KILN_REMOTE_URL", "git@git.example:project.git")
			if c.note {
				repo.Git("notes", "--ref=refs/notes/warden", "add", "-m", signedStatement(t, vector, repo, priv), "HEAD")
			}

			out, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet")
			if (code == ExitOK) != c.ok {
				t.Errorf("code = %d, want ok %v\n%s%s", code, c.ok, out, errOut)
			}
			if !c.ok && !strings.Contains(errOut, "waiting for a source proof") {
				t.Errorf("stderr does not say it waits: %q", errOut)
			}
		})
	}
}

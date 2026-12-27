package proofstatement

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// vector is one case of the producer's shared test vectors
// (testdata/statement-v2, pinned in PIN): a note, the question a reader
// asks, and the verdict the producer gives.
type vector struct {
	Description string `json:"description"`
	Question    struct {
		Commit          string   `json:"commit"`
		Tree            string   `json:"tree"`
		Keys            []string `json:"keys"`
		KeyFingerprints []string `json:"keyFingerprints"`
		RetiredKeys     []struct {
			Key    string `json:"key"`
			Covers bool   `json:"covers"`
		} `json:"retiredKeys"`
		Now             string   `json:"now"`
		MaxAgeSeconds   int      `json:"maxAgeSeconds"`
		RequiredSteps   []string `json:"requiredSteps"`
		ExecutedOnly    bool     `json:"executedOnly"`
		PolicyDigest    string   `json:"policyDigest"`
		Repository      string   `json:"repository"`
		ReferenceCommit string   `json:"referenceCommit"`
	} `json:"question"`
	History *struct {
		Parents    map[string][]string `json:"parents"`
		LastSigned map[string]string   `json:"lastSigned"`
	} `json:"history"`
	Note    string `json:"note"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
}

// refusesMore lists the cases kiln refuses although the producer accepts
// them (ADR 0022: a reader may refuse more, by name).
var refusesMore = map[string]string{}

// ADR 0022: kiln's reader gives every shared vector the producer's verdict
// and reason, and never accepts a case the producer refuses. Retired keys
// are judged by kiln's own ancestry walk over the case's history, checked
// against the producer's answer.
func TestEverySharedVector(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "statement-v2", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no vectors: %v", err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(f) //nolint:gosec // the test's own fixtures
			if err != nil {
				t.Fatal(err)
			}
			var v vector
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatalf("vector: %v", err)
			}
			got := Check([]byte(v.Note), questionOf(t, v))
			if why, ok := refusesMore[name]; ok {
				if got.Accepted || v.Verdict != "accept" {
					t.Errorf("listed as refused by kiln only (%s), but got %+v for a %s case", why, got, v.Verdict)
				}
				return
			}
			want := Verdict{Accepted: v.Verdict == "accept", Reason: v.Reason}
			// When a refusal for the future lifts is kiln's addition, not
			// the format's: the vectors pin the format's fields.
			got.CountsFrom = time.Time{}
			if got != want {
				t.Errorf("%s\ngot %+v, want %+v", v.Description, got, want)
			}
		})
	}
}

// questionOf is the question a vector asks, with retired keys judged by
// kiln's own ancestry walk over the case's history, checked against the
// producer's answer.
func questionOf(t *testing.T, v vector) Question {
	t.Helper()
	var err error
	q := Question{
		Commit: v.Question.Commit, Tree: v.Question.Tree, Keys: v.Question.Keys,
		KeyFingerprints: v.Question.KeyFingerprints,
		MaxAge:          time.Duration(v.Question.MaxAgeSeconds) * time.Second,
		RequiredSteps:   v.Question.RequiredSteps, ExecutedOnly: v.Question.ExecutedOnly,
		PolicyDigest: v.Question.PolicyDigest, Repository: v.Question.Repository,
		ReferenceCommit: v.Question.ReferenceCommit,
	}
	if q.Now, err = time.Parse(time.RFC3339, v.Question.Now); err != nil {
		t.Fatalf("now: %v", err)
	}
	for _, rk := range v.Question.RetiredKeys {
		covers := rk.Covers
		if v.History != nil {
			covers = Covers(v.History.Parents, v.History.LastSigned[rk.Key], q.Commit)
			if covers != rk.Covers {
				t.Errorf("kiln's ancestry walk says covers=%v, the producer %v", covers, rk.Covers)
			}
		}
		q.RetiredKeys = append(q.RetiredKeys, RetiredKey{Key: rk.Key, Covers: covers})
	}
	return q
}

// The reasons kiln gives are the producer's closed list.
func TestEveryReasonIsKnown(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("testdata", "statement-v2", "*.json"))
	for _, f := range files {
		raw, _ := os.ReadFile(f) //nolint:gosec // the test's own fixtures
		var v vector
		_ = json.Unmarshal(raw, &v)
		if v.Reason != "" && !slices.Contains(Reasons, v.Reason) {
			t.Errorf("%s: reason %q is not in kiln's list", filepath.Base(f), v.Reason)
		}
	}
}

package proofstatement

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// acceptedCase reads a shared vector the producer accepts, for kiln's own
// tests to change one thing about.
func acceptedCase(t *testing.T) ([]byte, Question) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "statement-v2", "accept-plain.json")) //nolint:gosec // the test's own fixtures
	if err != nil {
		t.Fatal(err)
	}
	var v vector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	now, err := time.Parse(time.RFC3339, v.Question.Now)
	if err != nil {
		t.Fatal(err)
	}
	q := Question{Commit: v.Question.Commit, Tree: v.Question.Tree, Keys: v.Question.Keys, Now: now}
	if got := Check([]byte(v.Note), q); !got.Accepted {
		t.Fatalf("the unchanged case is refused: %+v", got)
	}
	return []byte(v.Note), q
}

// A note past 1 MiB is refused before anything in it is read, even when
// it is otherwise a good note: the size is the reader's bound on work done
// for an unsigned input.
func TestANoteOverTheSizeLimitIsRefused(t *testing.T) {
	note, q := acceptedCase(t)
	padded := append(bytes.Repeat([]byte(" "), maxNoteSize), note...)
	if got := Check(padded, q); got != (Verdict{Reason: ReasonEnvelope}) {
		t.Errorf("got %+v for a %d-byte note", got, len(padded))
	}
}

// kiln's schema reader, keyword by keyword, on schemas small enough to
// show each one alone. The shared vectors cover the producer's schema; these
// cover what a later schema may lean on that no vector does yet.
func TestTheSchemaReaderKeywords(t *testing.T) {
	cases := []struct {
		name, schema, good, bad string
	}{
		{"type string", `{"type":"string"}`, `"a"`, `1`},
		{"type integer", `{"type":"integer"}`, `2`, `2.5`},
		{"type object", `{"type":"object"}`, `{}`, `[]`},
		{"type array", `{"type":"array"}`, `[]`, `{}`},
		{"type boolean", `{"type":"boolean"}`, `true`, `"true"`},
		{"minimum", `{"minimum":1}`, `1`, `0`},
		{"minLength counts characters", `{"minLength":2}`, `"äö"`, `"ä"`},
		{"additionalProperties false", `{"properties":{"a":{}},"additionalProperties":false}`, `{"a":1}`, `{"a":1,"b":2}`},
		{"required", `{"required":["a"]}`, `{"a":1}`, `{}`},
		{"const", `{"const":"x"}`, `"x"`, `"y"`},
		{"enum", `{"enum":["x","y"]}`, `"y"`, `"z"`},
		{"pattern", `{"pattern":"^a+$"}`, `"aa"`, `"ab"`},
		{"minItems", `{"minItems":1}`, `[1]`, `[]`},
		{"maxItems", `{"maxItems":1}`, `[1]`, `[1,2]`},
		{"items", `{"items":{"type":"string"}}`, `["a"]`, `["a",1]`},
		{"if then else", `{"if":{"const":1},"then":{"type":"integer"},"else":{"type":"string"}}`, `"a"`, `true`},
		{"$ref", `{"$defs":{"s":{"type":"string"}},"$ref":"#/$defs/s"}`, `"a"`, `1`},
		{"allOf", `{"allOf":[{"type":"string"},{"minLength":2}]}`, `"ab"`, `"a"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := loadSchema([]byte(c.schema))
			if err != nil {
				t.Fatal(err)
			}
			for doc, want := range map[string]bool{c.good: true, c.bad: false} {
				v, err := decodeStrict([]byte(doc))
				if err != nil {
					t.Fatal(err)
				}
				if got := s.valid(v, s.root); got != want {
					t.Errorf("%s: valid=%v, want %v", doc, got, want)
				}
			}
		})
	}
}

// A schema with a keyword kiln's reader doesn't know is refused when it is
// loaded, so a new constraint in the producer's schema can't be skipped
// silently: the vectors fail instead.
func TestAnUnknownSchemaKeywordIsRefused(t *testing.T) {
	for _, s := range []string{`{"uniqueItems":true}`, `{"properties":{"a":{"format":"date"}}}`, `{"$ref":"https://elsewhere/x"}`} {
		if _, err := loadSchema([]byte(s)); err == nil || !strings.Contains(err.Error(), "schema") {
			t.Errorf("%s loaded: %v", s, err)
		}
	}
	if loadErr != nil {
		t.Fatalf("the producer's schema doesn't load: %v", loadErr)
	}
}

// A statement refused for the future says when it can first count: the
// run's end less the clock skew allowed.
func TestAFutureRefusalSaysWhenItCounts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "statement-v2", "refuse-future.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v vector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	var env struct{ Payload string }
	if err := json.Unmarshal([]byte(v.Note), &env); err != nil {
		t.Fatal(err)
	}
	body, _ := base64.StdEncoding.DecodeString(env.Payload)
	var st struct {
		Predicate struct{ FinishedAt string } `json:"predicate"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	end, err := time.Parse(time.RFC3339Nano, st.Predicate.FinishedAt)
	if err != nil {
		t.Fatal(err)
	}
	got := Check([]byte(v.Note), questionOf(t, v))
	if got.Reason != ReasonFuture || !got.CountsFrom.Equal(end.Add(-clockSkew)) {
		t.Errorf("got %+v, want counts from %s", got, end.Add(-clockSkew))
	}
}

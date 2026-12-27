package config

import (
	"strings"
	"testing"
)

const statementPlan = `
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
prove:
%s
`

func statementDoc(prove string) string { return strings.Replace(statementPlan, "%s", prove, 1) }

// ADR 0022 step 2: a plan may build from a delivered statement, naming the
// steps it must show executed.
func TestAPlanBuildsFromAStatement(t *testing.T) {
	p := parse(t, statementDoc("  from: statement\n  require: [vet, test, lint]"))
	if !p.FromStatement() || len(p.Prove.Require) != 3 || p.Prove.Require[1] != "test" {
		t.Errorf("prove = %+v", p.Prove)
	}
	if parse(t, statementDoc("  from: warden")).FromStatement() {
		t.Error("from: warden read as a statement plan")
	}
}

// Every way a statement plan can be wrong is an error, never ignored.
func TestAStatementPlanThatCannotMeanWhatItSaysIsRefused(t *testing.T) {
	for name, c := range map[string]struct{ prove, says string }{
		"an unknown from":             {"  from: magic", "prove.from"},
		"require with from: warden":   {"  from: warden\n  require: [test]", "prove.require"},
		"no require":                  {"  from: statement", "prove.require"},
		"an empty require":            {"  from: statement\n  require: []", "prove.require"},
		"an empty step":               {"  from: statement\n  require: [test, \"\"]", "prove.require"},
		"a duplicate step":            {"  from: statement\n  require: [test, lint, test]", "prove.require"},
		"a step warden cannot name":   {"  from: statement\n  require: [\"../bin/sh\"]", "prove.require"},
		"a step with a space":         {"  from: statement\n  require: [\"unit test\"]", "prove.require"},
		"nox, which no gate runs":     {"  from: statement\n  require: [test]\n  nox: true", "prove.nox"},
		"setup, which no gate runs":   {"  from: statement\n  require: [test]\n  setup: npm ci", "prove.setup"},
		"materialize, no gate to use": {"  from: statement\n  require: [test]\n  materialize: [node_modules]", "prove.materialize"},
	} {
		t.Run(name, func(t *testing.T) {
			err := parseErr(t, statementDoc(c.prove))
			if !strings.Contains(err.Error(), c.says) {
				t.Errorf("error %q does not name %s", err, c.says)
			}
		})
	}
}

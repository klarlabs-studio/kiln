package envconfig

import (
	"strings"
	"testing"
	"time"
)

// ADR 0022 step 2: the steps every statement must show executed on this
// box, and how long a commit waits for its statement.
func TestTheBoxsStatementSettingsAreRead(t *testing.T) {
	env := LoadFrom(func(k string) string {
		return map[string]string{
			"KILN_STATEMENT_REQUIRE": " lint , test,",
			"KILN_STATEMENT_WAIT":    "6h",
		}[k]
	})
	if strings.Join(env.StatementRequire, ",") != "lint,test" || env.StatementWait != 6*time.Hour {
		t.Errorf("require = %q, wait = %s", env.StatementRequire, env.StatementWait)
	}
	if unset := LoadFrom(func(string) string { return "" }); unset.StatementRequire != nil || unset.StatementWait != 0 {
		t.Errorf("unset: require = %q, wait = %s", unset.StatementRequire, unset.StatementWait)
	}
}

// A minimum a statement can't carry, or named twice, stops boot naming the
// setting: dropped, the box would require less than the operator wrote.
func TestAMalformedStatementMinimumIsRefusedAtBoot(t *testing.T) {
	for _, bad := range []string{"../bin/sh", "unit test", "test,test", "-lint"} {
		env := LoadFrom(func(k string) string {
			if k == "KILN_STATEMENT_REQUIRE" {
				return bad
			}
			return ""
		})
		if err := env.validateStatementRequire(); err == nil || !strings.Contains(err.Error(), "KILN_STATEMENT_REQUIRE") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

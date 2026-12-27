package envconfig

import (
	"fmt"
	"regexp"
	"strings"
)

// fullCommitID is a full commit id as git writes it: SHA-1 or SHA-256.
var fullCommitID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// validateRetiredKeys refuses a KILN_RETIRED_KEYS entry that is not
// fingerprint@<full commit id of its last_signed> (#323), as warden's
// --retired-key does with exit 2. A malformed entry stops boot instead of
// being dropped: dropped, the operator would believe a retired key's proofs
// are lent when they are refused. The operator takes the values from the
// retired_keys of .warden.yaml on the reviewed default branch after the
// rotation merged (`git show origin/main:.warden.yaml`); `warden key list`
// shortens last_signed.
func (e Env) validateRetiredKeys() error {
	for _, entry := range e.RetiredKeys {
		fingerprint, bound, ok := strings.Cut(entry, "@")
		switch {
		case !ok:
			return retiredKeyError(entry, "no @<last_signed>")
		case fingerprint == "" || strings.ContainsAny(fingerprint, " \t"):
			return retiredKeyError(entry, "no fingerprint before the @")
		case !fullCommitID.MatchString(bound):
			return retiredKeyError(entry, "last_signed is not a full commit id (40 or 64 lowercase hex)")
		}
	}
	return nil
}

func retiredKeyError(entry, why string) error {
	return fmt.Errorf("KILN_RETIRED_KEYS: %q: %s; each entry is <fingerprint>@<full commit id of its last_signed>, "+
		"from retired_keys in .warden.yaml on the reviewed default branch", entry, why)
}

// stepName is warden's grammar for a step name.
var stepName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// validateStatementRequire refuses a KILN_STATEMENT_REQUIRE step no
// statement can carry, or one named twice: dropped, the box would require
// less than its operator wrote.
func (e Env) validateStatementRequire() error {
	seen := map[string]bool{}
	for _, s := range e.StatementRequire {
		switch {
		case !stepName.MatchString(s):
			return fmt.Errorf("KILN_STATEMENT_REQUIRE: %q is not a step name a statement can carry", s)
		case seen[s]:
			return fmt.Errorf("KILN_STATEMENT_REQUIRE names %q twice", s)
		}
		seen[s] = true
	}
	return nil
}

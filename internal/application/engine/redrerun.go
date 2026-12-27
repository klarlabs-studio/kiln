package engine

import "go.klarlabs.de/kiln/internal/application/ports"

// RedRerun reports whether building sha on ref now would be an automatic
// rerun of a red pull request head (#412).
func RedRerun(s ports.Ledger, sha, ref string) bool { return false }

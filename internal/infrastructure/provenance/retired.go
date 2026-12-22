package provenance

import "sync"

// retiredPins are the operator's retired signers (KILN_RETIRED_KEYS, #323),
// each fingerprint@last_signed, as warden's --retired-key takes them
// (warden#502, v0.49.0): after a signing-key rotation, a proof a retired
// key signed is lent only from its last_signed or an ancestor of it.
//
// A warden without the flag is not given it: its verify runs as before,
// refuses the retired key's proofs, and kiln proves the work again. That is
// said once per verifier, through warn, not on every verify.
type retiredPins struct {
	once sync.Once
}

// args are the --retired-key arguments for a verify under key, given what
// warden's help says it takes.
func (p *retiredPins) args(pins []string, help, key, binary string, warn func(string)) []string {
	if len(pins) == 0 {
		return nil
	}
	if !serves(help, "retired-key", key) {
		p.once.Do(func() {
			if warn != nil {
				warn("KILN_RETIRED_KEYS is set, but " + binary + " verify has no --retired-key for the " + key +
					" key (warden v0.49.0 adds it): proofs a retired key signed are refused, and the work is proven again")
			}
		})
		return nil
	}
	out := make([]string, 0, 2*len(pins))
	for _, pin := range pins {
		out = append(out, "--retired-key", pin)
	}
	return out
}

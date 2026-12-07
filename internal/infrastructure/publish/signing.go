package publish

// cosignSigning inserts the operator's signing flags after a cosign
// subcommand: the key (KILN_COSIGN_KEY) and, for a box that logs to its own
// Sigstore instance rather than the public one, the signing config and the
// trusted root that goes with it.
//
// One function for every signing call, image and release alike, so a
// signature and the provenance next to it cannot end up made by two different
// signers or written to two different logs.
//
// The trusted root is not optional when the signing config is set. cosign
// checks the log entry it has just written before it pushes the signature,
// and against the public root an entry in a private log does not count: it
// refuses its own signature with "not enough verified log entries".
// envconfig refuses the half-configured pair at boot.
func cosignSigning(key, signingConfig, trustedRoot string, args ...string) []string {
	if len(args) == 0 {
		return args
	}
	flags := make([]string, 0, 6)
	if key != "" {
		flags = append(flags, "--key", key)
	}
	if signingConfig != "" {
		flags = append(flags, "--signing-config", signingConfig)
	}
	if trustedRoot != "" {
		flags = append(flags, "--trusted-root", trustedRoot)
	}
	if len(flags) == 0 {
		return args
	}
	// After the subcommand, before the reference: cosign accepts flags in any
	// position, but keeping them adjacent to the subcommand keeps the logged
	// command readable.
	out := make([]string, 0, len(args)+len(flags))
	out = append(out, args[0])
	out = append(out, flags...)
	return append(out, args[1:]...)
}

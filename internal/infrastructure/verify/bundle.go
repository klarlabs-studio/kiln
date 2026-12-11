package verify

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// checkBundle establishes that an offline verification can be trusted to be
// about the named artifact, before cosign looks at anything.
//
// Two things, both refusals rather than caveats. The saved image must hold
// the digest the caller named: cosign verifies whatever the directory
// contains, and a bundle of some other signed image would pass in its
// place. And the trusted root must be pinned: without one cosign fetches the
// public root over the network, which is not offline and not what the
// caller decided to trust.
func checkBundle(opts Options) Link {
	if opts.TrustedRoot == "" {
		return Link{"bundle", Fail, "an offline verification needs a pinned trusted root " +
			"(--trusted-root, or signature.trustedRoot in the policy); without one cosign fetches the public root online"}
	}
	_, digest, ok := strings.Cut(opts.Reference, "@")
	if !ok {
		return Link{"bundle", Fail, "the reference names no digest to look for in the bundle"}
	}
	raw, err := os.ReadFile(filepath.Join(opts.Bundle, "index.json"))
	if err != nil {
		return Link{"bundle", Fail, fmt.Sprintf("%s is not an image saved with `cosign save --dir`: %v", opts.Bundle, err)}
	}
	var index struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		return Link{"bundle", Fail, fmt.Sprintf("%s: index.json is not an OCI index (`cosign save --dir`): %v", opts.Bundle, err)}
	}
	for _, m := range index.Manifests {
		if m.Digest == digest {
			return Link{"bundle", Pass, "saved image " + short(strings.TrimPrefix(digest, "sha256:")) + " from " + opts.Bundle + ", verified offline"}
		}
	}
	return Link{"bundle", Fail, fmt.Sprintf("%s does not hold %s: it is a saved copy of some other image", opts.Bundle, digest)}
}

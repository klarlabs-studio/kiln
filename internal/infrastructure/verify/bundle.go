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

// maxEnvelope bounds one attestation layer read from a saved image.
const maxEnvelope = 4 << 20

// layoutEnvelopes returns every DSSE envelope in a saved image's layers, one
// per line, as `cosign download attestation` prints them online. Nothing
// here is trusted: each is judged by the caller against the gate's keys.
func layoutEnvelopes(dir string) (string, error) {
	type descriptor struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
	}
	type manifest struct {
		Manifests []descriptor `json:"manifests"`
		Layers    []descriptor `json:"layers"`
	}
	read := func(digest string) ([]byte, error) {
		algo, hexsum, ok := strings.Cut(digest, ":")
		if !ok || strings.ContainsAny(hexsum, `/\.`) || algo != "sha256" {
			return nil, fmt.Errorf("unexpected digest %q in the saved image", digest)
		}
		path := filepath.Join(dir, "blobs", algo, hexsum)
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if info.Size() > maxEnvelope {
			return nil, fmt.Errorf("blob %s is larger than %d bytes", digest, maxEnvelope)
		}
		return os.ReadFile(path) //nolint:gosec // a blob of the saved image the caller named
	}

	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return "", err
	}
	var root manifest
	if err := json.Unmarshal(raw, &root); err != nil {
		return "", err
	}
	var out strings.Builder
	seen := map[string]bool{}
	queue := root.Manifests
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		if seen[d.Digest] {
			continue
		}
		seen[d.Digest] = true
		body, err := read(d.Digest)
		if err != nil {
			continue // a manifest the layout does not carry: not an attestation
		}
		var m manifest
		if json.Unmarshal(body, &m) != nil {
			continue
		}
		queue = append(queue, m.Manifests...)
		for _, l := range m.Layers {
			if !strings.Contains(l.MediaType, "dsse") {
				continue
			}
			env, err := read(l.Digest)
			if err != nil {
				return "", err
			}
			out.WriteString(strings.TrimSpace(string(env)))
			out.WriteString("\n")
		}
	}
	return out.String(), nil
}

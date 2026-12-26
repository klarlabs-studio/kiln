package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// entryDigestV1 names the encoding EntryDigest hashes. A kiln that encodes
// an entry differently must change it, so a digest from one encoding is never
// compared as equal to one from another: an image from the other encoding is
// then not reused, which is the safe side (#374).
const entryDigestV1 = "kiln.klarlabs.de/plan-entry/v1\n"

// EntryDigest is a digest of the plan entry as kiln read it: everything that
// decides what the entry builds and where it goes (image, tags, platforms,
// Dockerfile, context, arguments as written, secret ids, binaries). A
// release's provenance records it, so a later run of the same tag can tell
// an image this plan built from one another plan built (#374).
func (a Artifact) EntryDigest() string {
	raw, err := json.Marshal(a)
	if err != nil {
		// An Artifact is plain data; this cannot fail. If it ever did, a
		// digest of nothing would match nothing an earlier run recorded.
		return ""
	}
	sum := sha256.Sum256(append([]byte(entryDigestV1), raw...))
	return "sha256:" + hex.EncodeToString(sum[:])
}

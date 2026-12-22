#!/usr/bin/env bash
# Install one warden release into a directory, verified and pinned (#329).
#
#   scripts/ci-install-warden.sh <version> <sha256 of the linux_amd64 tarball> <dir>
#
# Three checks, each of which must pass:
#   1. checksums.txt is signed by warden's release workflow at that exact tag
#      (the cosign bundle, keyless, GitHub's OIDC issuer);
#   2. checksums.txt lists the tarball with the pinned sha256;
#   3. the downloaded tarball has the pinned sha256.
# So a release re-published under the same tag, with a valid signature but
# other bytes, still fails here: the pin moves only in a reviewed diff.
#
# Needs gh (with GH_TOKEN), cosign and sha256sum. Writes <dir>/warden.
set -euo pipefail

version=${1:?version, e.g. v0.49.0}
pinned=${2:?sha256 of warden_<version>_linux_amd64.tar.gz}
dest=${3:?directory to put warden in}
tarball="warden_${version#v}_linux_amd64.tar.gz"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"

gh release download "$version" --repo klarlabs-studio/warden \
	-p checksums.txt -p checksums.txt.bundle -p "$tarball"

cosign verify-blob --bundle checksums.txt.bundle \
	--certificate-identity "https://github.com/klarlabs-studio/warden/.github/workflows/release.yml@refs/tags/$version" \
	--certificate-oidc-issuer https://token.actions.githubusercontent.com checksums.txt

listed=$(awk -v f="$tarball" '$2 == f { print $1 }' checksums.txt)
if [ "$listed" != "$pinned" ]; then
	echo "checksums.txt lists $tarball as '$listed', the pin is $pinned" >&2
	exit 1
fi
echo "$pinned  $tarball" | sha256sum --check --strict

mkdir -p "$dest"
tar -xzf "$tarball" -C "$dest" warden
chmod 0755 "$dest/warden"
"$dest/warden" version

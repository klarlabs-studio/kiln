#!/usr/bin/env bash
# The nox gate of CI's "Security (nox)" job, run locally by the pre-push gate
# (.warden.yaml), so that both give the same answer before a push and not
# after it.
#
# Same as CI:
#   - the nox release and its sha256 come from the inputs ci.yml hands the
#     shared workflow; there is no second pin here;
#   - the linux/amd64 release archive, checked against that sha256;
#   - the committed tree, written the way a checkout writes it (read-tree and
#     checkout-index into a private index), which is what CI's checkout scans:
#     untracked and uncommitted files neither add nor hide findings, and
#     export-ignore or export-subst attributes, which an archive export obeys,
#     change nothing;
#   - `nox scan` and then `nox ci-gate` against .nox/baseline.json.
#
# Off linux/amd64 the same binary runs in a container, pinned by digest: the
# darwin builds of some nox releases cannot run (Nox-HQ/nox#1317), and another
# build would not prove what CI's does.
#
#   bash scripts/nox-gate.sh              run the gate
#   bash scripts/nox-gate.sh --print-pin  print the version and sha256 it uses
#   bash scripts/nox-gate.sh --export-tree DIR
#                                         write the tree the gate scans into DIR
set -euo pipefail

# alpine 3.25's linux/amd64 image, by its own digest: nox's linux build is
# static and needs nothing from the image but a place to run. The platform's
# own digest, not the index's: docker refuses an index digest together with
# --platform ("cannot overwrite digest").
readonly NOX_GATE_IMAGE="alpine@sha256:4982316723c1242097cdb63f1362899011d8f95168da8a619a774453b7d9e1c1"

root="$(git rev-parse --show-toplevel)"
ci_yml="$root/.github/workflows/ci.yml"

export_tree() {
	# HEAD's files as a checkout has them, through an index of our own so the
	# repository's index and worktree stay untouched.
	local dest="$1" index
	index="$(mktemp)"
	GIT_INDEX_FILE="$index" git -C "$root" read-tree HEAD
	GIT_INDEX_FILE="$index" git -C "$root" checkout-index --all --force --prefix="${dest%/}/"
	rm -f "$index"
}

if [[ "${1:-}" == "--export-tree" ]]; then
	export_tree "${2:?--export-tree needs a directory}"
	exit 0
fi

ci_input() {
	# The value of one `name: "value"` input in ci.yml, quotes removed.
	sed -n "s/^[[:space:]]*$1:[[:space:]]*\"\{0,1\}\([^\"#[:space:]]*\)\"\{0,1\}.*$/\1/p" "$ci_yml" | head -n 1
}

version="$(ci_input nox-version)"
sum="$(ci_input nox-sha256)"
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ || ! "$sum" =~ ^[0-9a-f]{64}$ ]]; then
	echo "nox-gate: ci.yml must pass nox-version and nox-sha256 to the shared workflow" >&2
	exit 2
fi

if [[ "${1:-}" == "--print-pin" ]]; then
	echo "$version $sum"
	exit 0
fi

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	else
		shasum -a 256 "$1" | cut -d' ' -f1
	fi
}

cache="${XDG_CACHE_HOME:-$HOME/.cache}/kiln/nox/$version"
archive="$cache/nox_${version}_linux_amd64.tar.gz"
mkdir -p "$cache"
if [[ ! -f "$archive" ]] || [[ "$(sha256_of "$archive")" != "$sum" ]]; then
	curl -fsSL --retry 3 --retry-delay 2 --retry-all-errors -o "$archive.part" \
		"https://github.com/nox-hq/nox/releases/download/v${version}/nox_${version}_linux_amd64.tar.gz"
	mv "$archive.part" "$archive"
fi
# Checked on every run, not only after a download: the cache is just a file.
if [[ "$(sha256_of "$archive")" != "$sum" ]]; then
	echo "nox-gate: $archive does not match ci.yml's nox-sha256; refusing to run it" >&2
	rm -f "$archive"
	exit 2
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/src"
tar -xzf "$archive" -C "$work/bin" nox
export_tree "$work/src"

if [[ "$(uname -s)/$(uname -m)" == "Linux/x86_64" ]]; then
	run_nox() { (cd "$work/src" && "$work/bin/nox" "$@"); }
else
	if ! command -v docker >/dev/null 2>&1; then
		echo "nox-gate: nox ${version} runs as its linux/amd64 build; this machine needs docker for it" >&2
		exit 2
	fi
	run_nox() {
		docker run --rm --platform linux/amd64 --user "$(id -u):$(id -g)" \
			-e HOME=/tmp -v "$work/bin:/opt/nox:ro" -v "$work/src:/src" -w /src \
			"$NOX_GATE_IMAGE" /opt/nox/nox "$@"
	}
fi

echo "nox-gate: nox ${version} on $(git -C "$root" rev-parse --short HEAD)"
# Like CI: the scan exits non-zero on any unsuppressed finding; ci-gate decides
# what is fatal (net-new critical/high above the baseline).
run_nox scan . -format json,sarif -output nox-results >"$work/scan.log" 2>&1 || true
if ! run_nox ci-gate --input nox-results/findings.json --baseline .nox/baseline.json; then
	echo "nox-gate: failed; the scan said:" >&2
	tail -n 20 "$work/scan.log" >&2
	exit 1
fi

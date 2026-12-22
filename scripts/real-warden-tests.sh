#!/usr/bin/env bash
# Run the real-warden tests (#329) and fail unless each did what the list
# says: passed, or, marked needs-510, skipped for that reason. A test that
# skips because a variable was renamed or a binary is missing, or that did
# not run at all, fails the job instead of turning it green.
#
#   KILN_TEST_WARDEN=... KILN_TEST_OLD_WARDEN=... scripts/real-warden-tests.sh
set -euo pipefail

: "${KILN_TEST_WARDEN:?names the pinned warden}"
: "${KILN_TEST_OLD_WARDEN:?names a warden from before merge-result proofs}"

root=$(cd "$(dirname "$0")/.." && pwd)
list="$root/scripts/real-warden-tests.txt"
out=$(mktemp)
trap 'rm -f "$out"' EXIT

pkgs=$(grep -v '^#' "$list" | awk 'NF { print $1 }' | sort -u)
names=$(grep -v '^#' "$list" | awk 'NF { print $2 }' | paste -sd '|' -)

cd "$root"
# The tests' own failures are reported below, with the rest.
# shellcheck disable=SC2086
go test -count=1 -json -run "^($names)\$" $pkgs >"$out" || true

failed=0
while read -r pkg name marker; do
	case "$pkg" in '' | '#'*) continue ;; esac
	path="go.klarlabs.de/kiln/${pkg#./}"
	action=$(jq -r --arg p "$path" --arg t "$name" \
		'select(.Package == $p and .Test == $t and (.Action == "pass" or .Action == "fail" or .Action == "skip")) | .Action' \
		"$out" | tail -n 1)
	said=$(jq -r --arg p "$path" --arg t "$name" \
		'select(.Package == $p and .Test == $t and .Action == "output") | .Output' "$out")
	want=pass
	[ "$marker" = needs-510 ] && want=skip
	if [ "$action" != "$want" ]; then
		echo "FAIL $name: ${action:-did not run}, want $want" >&2
		printf '%s' "$said" >&2
		failed=1
		continue
	fi
	if [ "$want" = skip ] && ! grep -q 'predates warden#510' <<<"$said"; then
		echo "FAIL $name: skipped for another reason than warden#510:" >&2
		printf '%s' "$said" >&2
		failed=1
		continue
	fi
	echo "ok   $name ($action)"
done <"$list"

if grep -q '"Action":"fail"' "$out" && [ "$failed" = 0 ]; then
	echo "FAIL: go test reported a failure outside the listed tests:" >&2
	jq -r 'select(.Action == "fail") | "\(.Package) \(.Test // "")"' "$out" >&2
	failed=1
fi
exit "$failed"

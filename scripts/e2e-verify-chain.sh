#!/usr/bin/env bash
# `kiln verify` from a clean machine, against artifacts kiln really built.
#
# scripts/e2e-verify.sh covers refusals only, because a signature without a
# transparency-log entry cannot verify and the public log is off limits for a
# throwaway test. This script runs a private log (scripts/local-sigstore.sh),
# so the positive path is real:
#
#   1. a repository gated by real warden is built, signed and attested by real
#      kiln into a local registry;
#   2. a container holding nothing but `kiln` and `cosign` — no clone, no
#      warden, no docker, no kiln state — verifies it N times with --policy,
#      and N times offline (--network none) from a `cosign save` copy;
#   3. the same container refuses, N times each: an image nobody signed, a tag
#      moved to an unsigned image, and an image signed with the right key but
#      attested as built by a builder the policy does not name.
#
#   scripts/e2e-verify-chain.sh [N]          # default N=10
#
# With KILN_E2E_GITHUB=1 it also verifies, from the same clean container, an
# image kiln did not build: ghcr.io/actions/actions-runner, attested by GitHub
# Actions (actions/attest-build-provenance), under a policy naming that
# workflow as the builder. That reads GHCR and the public Sigstore log, so it
# needs the network and is off by default.
#
# Requires go, docker, cosign >= 3, warden, openssl, curl, jq. Skips without
# them unless KILN_E2E_REQUIRE=1, in which case a missing tool is a failure.
# Leaves nothing behind. Prints one line per check and a summary; exits 1 if
# any check failed.
set -euo pipefail

N=${1:-10}
REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

missing=""
for tool in go docker cosign warden openssl curl jq; do
  command -v "$tool" >/dev/null 2>&1 || missing="$missing $tool"
done
if command -v docker >/dev/null 2>&1 && ! docker info >/dev/null 2>&1; then
  missing="$missing docker-daemon"
fi
if [ -n "$missing" ]; then
  if [ -n "${KILN_E2E_REQUIRE:-}" ]; then
    echo "FAIL: missing:$missing"
    exit 1
  fi
  echo "SKIP: not installed:$missing"
  exit 0
fi

WORK=$(mktemp -d)
WORK=$(cd "$WORK" && pwd -P)
VERIFIER=kiln-verifier-e2e:$$
# shellcheck disable=SC2329 # invoked by the trap
cleanup() {
  "$REPO_ROOT/scripts/local-sigstore.sh" stop "$WORK/sigstore" >/dev/null 2>&1 || true
  docker rmi -f "$VERIFIER" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

# The docker socket has to survive the HOME switch below.
if [ -z "${DOCKER_HOST:-}" ] && [ -S "$HOME/.docker/run/docker.sock" ]; then
  export DOCKER_HOST=unix://$HOME/.docker/run/docker.sock
fi
# The private log and registry. REGISTRY_PORT/REKOR_PORT may be overridden.
"$REPO_ROOT/scripts/local-sigstore.sh" start "$WORK/sigstore" >/dev/null
# shellcheck disable=SC1091
. "$WORK/sigstore/env"

echo "building kiln for the host and for the verifier image"
(cd "$REPO_ROOT" && go build -o "$WORK/bin/kiln" ./cmd/kiln)
arch=$(docker version --format '{{.Server.Arch}}')
(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "$WORK/image/kiln" ./cmd/kiln)
cat >"$WORK/image/Dockerfile" <<'EOF'
# The clean machine: cosign's own image, plus kiln. Nothing else — no git, no
# warden, no docker, no shell beyond what the base carries.
FROM gcr.io/projectsigstore/cosign:v3.1.4
COPY kiln /usr/local/bin/kiln
WORKDIR /tmp
ENTRYPOINT ["/usr/local/bin/kiln"]
EOF
docker build -q -t "$VERIFIER" "$WORK/image" >/dev/null

# --- 1. the builder side: a fresh HOME, a gated repository, a kiln publish --
export HOME=$WORK/home
mkdir -p "$HOME"
export GIT_CONFIG_NOSYSTEM=1 KILN_SLOT_DIR=$WORK/slots PATH="$WORK/bin:$PATH"
for v in $(env | sed -n -e 's/^\(KILN_[A-Z_]*\)=.*/\1/p'); do
  case "$v" in KILN_COSIGN_SIGNING_CONFIG|KILN_COSIGN_TRUSTED_ROOT|KILN_E2E_*|KILN_SLOT_DIR) ;; *) unset "$v" ;; esac
done
unset GITHUB_TOKEN GH_TOKEN
git config --global user.name "kiln e2e"
git config --global user.email "e2e@example.invalid"
git config --global init.defaultBranch main

mkdir -p "$WORK/keys"
(cd "$WORK/keys" && COSIGN_PASSWORD='' cosign generate-key-pair >/dev/null 2>&1)
export KILN_COSIGN_KEY=$WORK/keys/cosign.key COSIGN_PASSWORD=''

git init -q --bare "$WORK/remote.git"
git clone -q "$WORK/remote.git" "$WORK/app" 2>/dev/null
cd "$WORK/app"
printf 'FROM scratch\nCOPY hello.txt /hello.txt\n' >Dockerfile
echo "hello from $$" >hello.txt
git add -A && git commit -qm "feat: app"
warden init >/dev/null 2>&1
kiln init >/dev/null
IMAGE=$KILN_E2E_REGISTRY/kiln-e2e-chain
sed -i.bak "s#^\(    image: \).*#\1$IMAGE#" .kiln.yaml && rm -f .kiln.yaml.bak
git add -A && git commit -qm "ci: gate and pipeline"
git push -q origin main

echo "publishing with kiln (real warden gate, real cosign, private log)"
kiln run --sha HEAD --event push --ref refs/heads/main >"$WORK/publish.log" 2>&1 || {
  echo "FAIL: kiln run"; tail -20 "$WORK/publish.log"; exit 1
}
DIGEST=$(kiln status | sed -n 's/^digest *//p')
GOOD=$IMAGE@$DIGEST
SOURCE_KEY=$(warden key show | sed -n 's/^public key: *//p')

# --- 2. the policy, written the way a consumer would ------------------------
V=$WORK/verifier
mkdir -p "$V"
cp "$WORK/keys/cosign.pub" "$KILN_COSIGN_TRUSTED_ROOT" "$V/"
# cosign writes the trusted root 0600 and cp keeps the mode. The verifier image
# runs as a non-root user, so on Linux it could not read the file: every
# signature check failed "permission denied". Docker Desktop's file sharing
# ignores the mode, which is why this passed on a Mac. Everything here is
# public material.
chmod a+r "$V"/*
cat >"$V/policy.yaml" <<EOF
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: /v/cosign.pub
  trustedRoot: /v/trusted_root.json
provenance:
  builders: [https://github.com/klarlabs-studio/kiln@]
source:
  keys: ["$SOURCE_KEY"]
  required: true
EOF

# --- 3. the hostile cases ----------------------------------------------------
other() { # other <dir> <ref>: build and push an image kiln never saw
  mkdir -p "$WORK/$1"
  printf 'FROM scratch\nCOPY x /x\n' >"$WORK/$1/Dockerfile"
  echo "$1 $$" >"$WORK/$1/x"
  docker build -q -t "$2" "$WORK/$1" >/dev/null
  docker push -q "$2" >/dev/null
  docker inspect --format='{{index .RepoDigests 0}}' "$2"
}

UNSIGNED=$(other unsigned "$KILN_E2E_REGISTRY/kiln-e2e-unsigned:v1")

# A tag kiln published, moved to an image nobody signed.
other retagged "$IMAGE:latest" >/dev/null
RETAGGED=$IMAGE:latest

# Signed with the trusted key and attested, but by a builder the policy does
# not name: kiln's own provenance with the builder id swapped. cosign accepts
# the signature; only the builder link can catch it.
WRONG=$(other wrongbuilder "$KILN_E2E_REGISTRY/kiln-e2e-wrong-builder:v1")
cosign verify-attestation --key "$WORK/keys/cosign.pub" --trusted-root "$KILN_COSIGN_TRUSTED_ROOT" \
  --type https://slsa.dev/provenance/v1 "$GOOD" 2>/dev/null | head -1 |
  jq -r .payload | base64 -d |
  jq '.predicate | .runDetails.builder.id = "https://github.com/actions/runner/github-hosted"' \
    >"$WORK/wrong-predicate.json"
sign_args=(--key "$KILN_COSIGN_KEY" --signing-config "$KILN_COSIGN_SIGNING_CONFIG"
  --trusted-root "$KILN_COSIGN_TRUSTED_ROOT" --yes)
cosign sign "${sign_args[@]}" "$WRONG" >/dev/null 2>&1
cosign attest "${sign_args[@]}" --type https://slsa.dev/provenance/v1 \
  --predicate "$WORK/wrong-predicate.json" "$WRONG" >/dev/null 2>&1

# --- 4. verify from the clean machine ---------------------------------------
verify() {
  if [ -n "${OFFLINE:-}" ]; then
    # No network at all: the saved copy and the pinned root are everything.
    docker run --rm --network none -v "$V:/v:ro" \
      "$VERIFIER" verify --policy /v/policy.yaml --bundle /v/saved "$1"
    return
  fi
  docker run --rm --network "container:$KILN_E2E_REGISTRY_CONTAINER" -v "$V:/v:ro" \
    "$VERIFIER" verify --policy /v/policy.yaml "$1"
}

indent() { while IFS= read -r line; do printf '    %s\n' "$line"; done <<<"$1"; }

fail=0
run_case() { # run_case <name> <want: pass|refuse> <must contain> <ref>
  local name=$1 want=$2 needle=$3 ref=$4 ok=0 i out rc
  for i in $(seq 1 "$N"); do
    set +e
    out=$(verify "$ref" 2>&1)
    rc=$?
    set -e
    if { [ "$want" = pass ] && [ $rc -eq 0 ]; } || { [ "$want" = refuse ] && [ $rc -ne 0 ]; }; then
      if grep -qF -- "$needle" <<<"$out"; then
        ok=$((ok + 1))
        continue
      fi
    fi
    echo "  run $i of $name (exit $rc):"
    indent "$out"
  done
  printf '%-46s %2d/%d\n' "$name" "$ok" "$N"
  [ "$ok" -eq "$N" ] || fail=1
}

echo
echo "verifier: $(docker run --rm --entrypoint /ko-app/cosign "$VERIFIER" version 2>&1 | sed -n 's/^GitVersion: *//p') cosign, kiln only; no clone"
run_case "kiln-built image verifies end to end" pass "chain verified end to end" "$GOOD"
# Each refusal must be for its own reason. Matching only "FAIL signature" let
# an unreadable trust root count as a refused unsigned image: right exit code,
# wrong reason, 10/10.
run_case "an unsigned image is refused" refuse "no signatures found" "$UNSIGNED"
run_case "a tag moved to an unsigned image is refused" refuse "no signatures found" "$RETAGGED"
run_case "a builder the policy does not name is refused" refuse "which the policy does not allow" "$WRONG"

# --- 5. offline: the same artifact from a `cosign save` copy ----------------
# Saved on this host, with the registry; verified in a container with no
# network, so neither the registry nor the transparency log can be reached.
cosign save --dir "$V/saved" "$GOOD" >/dev/null
chmod -R a+rX "$V/saved"
OFFLINE=1 run_case "offline from a saved copy verifies end to end" pass "chain verified end to end" "$GOOD"
# The saved copy is GOOD; naming another image must not borrow its signatures.
OFFLINE=1 run_case "a saved copy of another image is refused" refuse "does not hold" "$UNSIGNED"

# The same artifact, without the private trust root: refused, and saying why.
cat >"$V/no-root.yaml" <<EOF
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: /v/cosign.pub
EOF
set +e
out=$(docker run --rm --network "container:$KILN_E2E_REGISTRY_CONTAINER" -v "$V:/v:ro" \
  "$VERIFIER" verify --policy /v/no-root.yaml "$GOOD" 2>&1)
set -e
if grep -qF -- "--trusted-root" <<<"$out"; then
  printf '%-46s ok\n' "a private log without its root names the fix"
else
  printf '%-46s FAIL\n' "a private log without its root names the fix"
  indent "$out"
  fail=1
fi

if [ -n "${KILN_E2E_GITHUB:-}" ]; then
  # Pinned by digest: the tag moves, and a verification of "whatever latest is
  # today" is not a reproducible result.
  GHA=ghcr.io/actions/actions-runner@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300
  GHA_WORKFLOW=https://github.com/actions/runner/.github/workflows/docker-publish.yml@refs/heads/main
  printf '%s\n' "apiVersion: kiln.klarlabs.de/v1" "kind: VerificationPolicy" "signature:" \
    "  identity: $GHA_WORKFLOW" "  issuer: https://token.actions.githubusercontent.com" \
    "provenance:" "  builders: [$GHA_WORKFLOW]" >"$V/github.yaml"
  sed "s#  builders: .*#  builders: [https://github.com/klarlabs-studio/kiln@]#" \
    "$V/github.yaml" >"$V/github-kiln-only.yaml"

  gh_case() { # gh_case <name> <policy> <want: pass|refuse> <must contain>
    local ok=0 i out rc
    for i in $(seq 1 "$N"); do
      set +e
      out=$(docker run --rm -v "$V:/v:ro" "$VERIFIER" verify --policy "/v/$2" "$GHA" 2>&1)
      rc=$?
      set -e
      if { [ "$3" = pass ] && [ $rc -eq 0 ]; } || { [ "$3" = refuse ] && [ $rc -ne 0 ]; }; then
        if grep -qF -- "$4" <<<"$out"; then
          ok=$((ok + 1))
          continue
        fi
      fi
      echo "  run $i of $1 (exit $rc):"
      indent "$out"
    done
    printf '%-46s %2d/%d\n' "$1" "$ok" "$N"
    [ "$ok" -eq "$N" ] || fail=1
  }
  gh_case "a GitHub Actions build verifies by its policy" github.yaml pass "ok       builder"
  gh_case "the same build under a kiln-only policy fails" github-kiln-only.yaml refuse "FAIL     builder"
fi

exit $fail

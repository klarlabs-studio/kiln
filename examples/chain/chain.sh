#!/usr/bin/env bash
# Warden → Kiln → RollOps, on one machine, from nothing, with every result
# checkable by somebody who trusts none of the three.
#
#   examples/chain/chain.sh OUT
#
# What runs, all of it local:
#
#   1. a private transparency log and registry (scripts/local-sigstore.sh), so
#      nothing reaches the public Sigstore log;
#   2. a RollOps CLI built from a pinned commit, in-process against a SQLite
#      file — no daemon, no cluster, no shared state;
#   3. warden gates a commit, kiln builds, signs and attests it;
#   4. the REGISTRAR — the step ADR 0002 decided should replace the manual admin
#      registration — verifies the image with `kiln verify --policy` first, and
#      only then registers the artifact and creates the release in RollOps, with
#      the source read from the provenance that verified;
#   5. a third party verifies the registered digest back to the commit's warden
#      verdict with public material only: the cosign public key, the log's
#      trusted root and the gate's public key (transcript in OUT);
#   6. an image signed with the same key, from a commit warden never gated, is
#      refused by the registrar, which names the missing link.
#
# What it does NOT do: deploy. RollOps deploys OCI images only through its
# kubernetes driver, and this example uses no cluster. It ends where RollOps'
# DesiredRelease watch would start: a release in the catalog. ADR 0002 lists
# what is missing between the two.
#
# Requires go, docker, cosign >= 3, warden, jq, openssl, curl.
# Environment: KILN (a kiln binary; default: build from this checkout),
# ROLLOPS_COMMIT (default below).
set -euo pipefail

OUT=${1:?usage: $0 OUT}
ROLLOPS_COMMIT=${ROLLOPS_COMMIT:-bee7707a5169a9665f11a5e0ff897389a9c41df5}
REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)

mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd -P)
if [ -n "$(ls -A "$OUT")" ]; then
  echo "$OUT is not empty; give an empty or new directory" >&2
  exit 64
fi
mkdir -p "$OUT/bin" "$OUT/home" "$OUT/public"
: >"$OUT/timings"

phase_start=0
phase() { phase_start=$(date +%s); echo "== $1"; }
done_phase() { printf '%-34s %4ss\n' "$1" "$(( $(date +%s) - phase_start ))" | tee -a "$OUT/timings"; }

real_docker_host=${DOCKER_HOST:-}
if [ -z "$real_docker_host" ] && [ -S "$HOME/.docker/run/docker.sock" ]; then
  real_docker_host=unix://$HOME/.docker/run/docker.sock
fi
[ -n "$real_docker_host" ] && export DOCKER_HOST=$real_docker_host
total_start=$(date +%s)

# --- 1. tools --------------------------------------------------------------
phase "tools: kiln, rollops (pinned), private log and registry"
if [ -n "${KILN:-}" ]; then
  cp "$KILN" "$OUT/bin/kiln"
else
  (cd "$REPO_ROOT" && go build -o "$OUT/bin/kiln" ./cmd/kiln)
fi
GOBIN="$OUT/bin" go install "go.klarlabs.de/rollops/cmd/rollops@$ROLLOPS_COMMIT"
"$REPO_ROOT/scripts/local-sigstore.sh" start "$OUT/sigstore" >/dev/null
trap '"$REPO_ROOT/scripts/local-sigstore.sh" stop "$OUT/sigstore" >/dev/null 2>&1 || true' EXIT
# shellcheck disable=SC1091
. "$OUT/sigstore/env"
done_phase "tools"

# Everything below runs as a newcomer would: empty HOME, nothing inherited.
for v in $(env | sed -n -e 's/^\(KILN_[A-Z_]*\)=.*/\1/p' -e 's/^\(ROLLOPS_[A-Z_]*\)=.*/\1/p'); do
  case "$v" in KILN_COSIGN_SIGNING_CONFIG|KILN_COSIGN_TRUSTED_ROOT|KILN_E2E_*) ;; *) unset "$v" ;; esac
done
unset GITHUB_TOKEN GH_TOKEN
export HOME=$OUT/home GIT_CONFIG_NOSYSTEM=1 KILN_SLOT_DIR=$OUT/slots PATH="$OUT/bin:$PATH"
git config --global user.name "chain example"
git config --global user.email "chain@example.invalid"
git config --global init.defaultBranch main

# --- 2. RollOps: a project, once ------------------------------------------
phase "rollops: catalog project"
export ROLLOPS_DB=$OUT/rollops.sqlite
unset ROLLOPS_DAEMON
PROJECT=$(rollops project create chain-example --output json 2>>"$OUT/rollops.log" | jq -er .id)
done_phase "rollops project"

# --- 3. warden gates, kiln builds and signs --------------------------------
phase "warden + kiln: gate, build, sign, attest"
# The remote here is a local bare repository. kiln records any http(s) or ssh
# remote as the source, but a local path names nothing a reader could resolve,
# and RollOps refuses a release without a repository. GITHUB_REPOSITORY is
# kiln's documented override for exactly that.
export GITHUB_REPOSITORY=example/chain-example
(cd "$OUT" && COSIGN_PASSWORD='' cosign generate-key-pair >/dev/null 2>&1)
export KILN_COSIGN_KEY=$OUT/cosign.key COSIGN_PASSWORD=''
git init -q --bare "$OUT/remote.git"
git clone -q "$OUT/remote.git" "$OUT/app" 2>/dev/null
cd "$OUT/app"
printf 'FROM scratch\nCOPY index.html /index.html\n' >Dockerfile
echo "<h1>chain example $(date +%s)</h1>" >index.html
git add -A && git commit -qm "feat: app"
warden init >/dev/null 2>&1
kiln init >/dev/null
IMAGE=$KILN_E2E_REGISTRY/chain-example
sed -i.bak "s#^\(    image: \).*#\1$IMAGE#" .kiln.yaml && rm -f .kiln.yaml.bak
git add -A && git commit -qm "ci: gate and pipeline"
git push -q origin main
kiln run --sha HEAD --event push --ref refs/heads/main >"$OUT/kiln-run.log" 2>&1
DIGEST=$(kiln status | sed -n 's/^digest *//p')
GOOD=$IMAGE@$DIGEST
COMMIT=$(git rev-parse HEAD)
done_phase "gate + build + sign"

# --- the public material a third party gets ---------------------------------
cp "$OUT/cosign.pub" "$KILN_COSIGN_TRUSTED_ROOT" "$OUT/public/"
GATE_KEY=$(warden key show | sed -n 's/^public key: *//p')
cat >"$OUT/public/policy.yaml" <<EOF
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: $OUT/public/cosign.pub
  trustedRoot: $OUT/public/trusted_root.json
provenance:
  builders: [https://github.com/klarlabs-studio/kiln@]
source:
  keys: ["$GATE_KEY"]
  required: true
EOF

# --- 4. the registrar: verify, then register ---------------------------------
# register <image@digest>: prints the release id, or refuses with the report.
register() {
  local ref=$1 report rc artifact
  set +e
  report=$(kiln verify --policy "$OUT/public/policy.yaml" --json "$ref" 2>>"$OUT/verify.log")
  rc=$?
  set -e
  if [ $rc -ne 0 ] || [ "$(jq -r .complete <<<"$report")" != true ]; then
    echo "REFUSED $ref" >&2
    jq -r '.links[] | select(.status != "ok") | "  \(.status)  \(.name): \(.detail)"' <<<"$report" >&2
    return 1
  fi
  local digest=${ref##*@} commit repo srcref version
  commit=$(jq -r .sourceCommit <<<"$report")
  repo=$(jq -r '.sourceRepository // ""' <<<"$report")
  srcref=$(jq -r '.sourceRef // ""' <<<"$report")
  if [ -z "$repo" ]; then
    echo "REFUSED $ref: the provenance names no source repository, and a RollOps release needs one" >&2
    return 1
  fi
  version="sha-${commit:0:7}"
  case "$srcref" in refs/tags/*) version=${srcref#refs/tags/} ;; esac

  jq -n --arg p "$PROJECT" --arg d "$digest" --arg loc "$ref" '{
    projectId: $p, kind: "ARTIFACT_KIND_OCI_IMAGE", digest: $d, locator: $loc,
    provenance: {kind: "provenance", format: "https://slsa.dev/provenance/v1",
                 locator: ("oci://" + $loc), digest: $d}
  }' >"$OUT/artifact.json"
  artifact=$(rollops artifact register "$OUT/artifact.json" --output json 2>>"$OUT/rollops.log" | jq -er .id)
  jq -n --arg p "$PROJECT" --arg a "$artifact" --arg v "$version" --arg c "$commit" \
    --arg r "$repo" --arg ref "$srcref" --arg k "kiln:$digest" '{
    projectId: $p, version: $v, idempotencyKey: $k,
    source: {provider: "git", repository: $r, revision: $c, ref: $ref},
    artifacts: [{role: "app", artifactId: $a}]
  }' >"$OUT/release.json"
  rollops release create "$OUT/release.json" --output json 2>>"$OUT/rollops.log" | jq -er .id
}

phase "registrar: verify, then register in RollOps"
RELEASE=$(register "$GOOD")
done_phase "verify + register"

# --- 5. a third party, with public material only ----------------------------
phase "third party: digest back to the warden verdict"
{
  echo "# $(date -u +%Y-%m-%dT%H:%M:%SZ) — verified with: cosign.pub, trusted_root.json, the gate's public key"
  echo "\$ kiln verify --policy policy.yaml $GOOD"
  (cd / && kiln verify --policy "$OUT/public/policy.yaml" "$GOOD" 2>&1)
} >"$OUT/third-party-transcript.txt"
done_phase "third-party verification"

# --- 6. an ungated commit, signed with the same key ---------------------------
phase "ungated commit: refused, naming the link"
# A developer who never installed warden: a fresh clone has no hooks, so the
# commit is made without the gate ever running, and nothing pushes it.
git clone -q "$OUT/remote.git" "$OUT/ungated" 2>/dev/null
cd "$OUT/ungated"
echo "<h1>never gated</h1>" >index.html
git commit -qam "feat: never gated"
UNGATED_COMMIT=$(git rev-parse HEAD)
docker build -q -t "$IMAGE:ungated" . >/dev/null
docker push -q "$IMAGE:ungated" >/dev/null
UNGATED=$(docker inspect --format='{{index .RepoDigests 0}}' "$IMAGE:ungated")
sign=(--key "$KILN_COSIGN_KEY" --signing-config "$KILN_COSIGN_SIGNING_CONFIG" --trusted-root "$KILN_COSIGN_TRUSTED_ROOT" --yes)
cosign sign "${sign[@]}" "$UNGATED" >/dev/null 2>&1
kiln attest --subject "$UNGATED" --commit "$UNGATED_COMMIT" --repo example/chain \
  --builder https://github.com/klarlabs-studio/kiln@v0.0.0-forged --ref refs/heads/main >"$OUT/forged.json"
# kiln attest prints the predicate itself, ready for cosign attest.
cosign attest "${sign[@]}" --type https://slsa.dev/provenance/v1 --predicate "$OUT/forged.json" "$UNGATED" >/dev/null 2>&1
if register "$UNGATED" 2>"$OUT/ungated-refusal.txt"; then
  echo "FAIL: the ungated image was registered"; exit 1
fi
done_phase "ungated refusal"

printf '%-34s %4ss\n' TOTAL "$(( $(date +%s) - total_start ))" | tee -a "$OUT/timings"
echo
echo "commit $COMMIT"
echo "image  $GOOD"
echo "release $RELEASE in project $PROJECT (RollOps catalog: $ROLLOPS_DB)"
echo
echo "third party:"; sed 's/^/  /' "$OUT/third-party-transcript.txt"
echo
echo "ungated $UNGATED_COMMIT:"; sed 's/^/  /' "$OUT/ungated-refusal.txt"

#!/usr/bin/env bash
# A throwaway private Sigstore for tests and measurements: a Rekor v2 log
# (rekor-tiles, POSIX storage) and an OCI registry, both on loopback.
#
# Why: cosign's default writes every signature to the PUBLIC transparency log.
# A test or a measurement must not leave entries there, and without a log the
# positive path (a good artifact verifying clean) cannot be exercised at all,
# because cosign refuses a signature that has no log entry.
#
#   scripts/local-sigstore.sh start DIR   # prints the environment to export
#   scripts/local-sigstore.sh stop DIR
#
# start writes DIR/env with KILN_COSIGN_SIGNING_CONFIG, KILN_COSIGN_TRUSTED_ROOT,
# KILN_E2E_REGISTRY and KILN_E2E_REGISTRY_CONTAINER (the registry's container,
# whose network namespace a verifier container can join). Requires go, docker, cosign >= 3, openssl, curl.
#
# Two details that cost an afternoon, recorded so they cost nobody else one:
# - sigstore-go checks a Rekor v2 checkpoint against the trusted root's URL
#   HOST, without the port, so the log's --hostname must be exactly that host
#   ("localhost"), not "localhost:3300" and not a made-up origin.
# - The log key must be ECDSA. For ed25519 rekor-tiles derives the log id from
#   the origin and the key, while `cosign trusted-root create` derives it from
#   the key alone; the ids disagree and every entry is silently skipped
#   ("not enough verified log entries: 0 < 1").
set -euo pipefail

REKOR_VERSION=${REKOR_VERSION:-v2.4.9}
REKOR_PORT=${REKOR_PORT:-3300}
REGISTRY_PORT=${REGISTRY_PORT:-5577}

cmd=${1:-}
dir=${2:-}
if [ -z "$cmd" ] || [ -z "$dir" ]; then
  echo "usage: $0 start|stop DIR" >&2
  exit 64
fi
mkdir -p "$dir"
dir=$(cd "$dir" && pwd)
registry_name="kiln-sigstore-registry-$REGISTRY_PORT"

stop() {
  if [ -f "$dir/rekor.pid" ]; then
    kill "$(cat "$dir/rekor.pid")" 2>/dev/null || true
    rm -f "$dir/rekor.pid"
  fi
  docker rm -f "$registry_name" >/dev/null 2>&1 || true
}

# spec joins its arguments with commas: the form cosign's --rekor takes.
spec() {
  local IFS=,
  echo "$*"
}

start() {
  stop
  for tool in go docker cosign openssl curl; do
    command -v "$tool" >/dev/null 2>&1 || { echo "missing: $tool" >&2; exit 69; }
  done

  if [ ! -x "$dir/bin/rekor-server-posix" ]; then
    # GOTOOLCHAIN=auto for this one install: rekor-tiles declares a newer Go
    # than kiln builds with (v2.4.9 needs >= 1.27.3), and setup-go exports
    # GOTOOLCHAIN=local, which refuses it. auto fetches the toolchain the
    # module names, checksum-verified against sum.golang.org. It is a test
    # fixture's toolchain; kiln's own build still uses go.mod's.
    GOTOOLCHAIN=auto GOBIN="$dir/bin" go install "github.com/sigstore/rekor-tiles/v2/cmd/rekor-server/posix@$REKOR_VERSION"
    mv "$dir/bin/posix" "$dir/bin/rekor-server-posix"
  fi

  rm -rf "$dir/log"
  mkdir -p "$dir/log"
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/rekor.key" 2>/dev/null
  openssl pkey -in "$dir/rekor.key" -pubout -out "$dir/rekor.pub"

  "$dir/bin/rekor-server-posix" serve \
    --http-address 127.0.0.1 --http-port "$REKOR_PORT" \
    --grpc-address 127.0.0.1 --grpc-port "$((REKOR_PORT + 1))" \
    --http-metrics-port "$((REKOR_PORT + 2))" \
    --hostname localhost \
    --storage-dir "$dir/log" \
    --signer-filepath "$dir/rekor.key" \
    --checkpoint-interval 2s >"$dir/rekor.log" 2>&1 &
  echo $! >"$dir/rekor.pid"

  for _ in $(seq 1 30); do
    curl -fs "http://localhost:$REKOR_PORT/healthz" >/dev/null 2>&1 && break
    sleep 1
  done
  curl -fs "http://localhost:$REKOR_PORT/healthz" >/dev/null || {
    echo "rekor did not start; see $dir/rekor.log" >&2
    exit 1
  }

  # Listening on the same port inside as outside, so a container started with
  # --network container:$registry_name reaches it at the very reference the
  # host pushed to. Signatures name the repository; a verifier that had to
  # use another host name would be checking a different reference.
  docker run -d --name "$registry_name" -e "REGISTRY_HTTP_ADDR=0.0.0.0:$REGISTRY_PORT" \
    -p "127.0.0.1:$REGISTRY_PORT:$REGISTRY_PORT" registry:2 >/dev/null

  # cosign takes each log as one comma-separated spec; the parts are named
  # here so each is readable on its own. The validity start only has to
  # precede every entry this log will hold.
  local rekor_url="http://localhost:$REKOR_PORT"
  local valid_from="2026-01-01T00:00:00Z"
  local trusted_spec signing_spec
  trusted_spec=$(spec "url=$rekor_url" "public-key=$dir/rekor.pub" "start-time=$valid_from")
  signing_spec=$(spec "url=$rekor_url" "api-version=2" "start-time=$valid_from" "operator=local")

  cosign trusted-root create \
    --no-default-fulcio --no-default-ctfe --no-default-tsa --no-default-rekor \
    --rekor="$trusted_spec" \
    --out "$dir/trusted_root.json"
  cosign signing-config create \
    --rekor="$signing_spec" \
    --rekor-config=ANY \
    --out "$dir/signing_config.json"

  cat >"$dir/env" <<EOF
export KILN_COSIGN_SIGNING_CONFIG=$dir/signing_config.json
export KILN_COSIGN_TRUSTED_ROOT=$dir/trusted_root.json
export KILN_E2E_REGISTRY=localhost:$REGISTRY_PORT
export KILN_E2E_REGISTRY_CONTAINER=$registry_name
EOF
  cat "$dir/env"
}

case "$cmd" in
  start) start ;;
  stop) stop ;;
  *) echo "usage: $0 start|stop DIR" >&2; exit 64 ;;
esac

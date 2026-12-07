#!/usr/bin/env bash
# Times the README's onboarding path from a clean HOME, for docs/evidence/.
#
#   scripts/onboarding-measure.sh go        OUT   # fresh Go service → green prove on a PR
#   scripts/onboarding-measure.sh container OUT   # Node + Dockerfile + postgres → signed, attested image
#
# What it measures: the wall time of the documented commands, run in order
# from an empty HOME (no git identity, no warden key, no cosign key, no kiln
# state), against a fresh repository with a local bare remote. The clock
# starts after the application exists and stops at the outcome the strategy
# names. It does NOT measure a human reading the README: that is what the
# external trial (priority 5) is for.
#
# Environment:
#   KILN           kiln binary under test (default: kiln on PATH)
#   SIGSTORE_DIR   a `scripts/local-sigstore.sh start` directory; required for
#                  the container target, so no signature reaches the public log
#   GITHUB_REPO    owner/name of an empty repository to use as the remote; the
#                  Go target then posts its check to a real pull request.
#                  Needs `gh` logged in. Leave unset for a local remote.
#
# Each step's output goes to OUT/steps/<n>-<name>.log; OUT/result prints the
# timings. Exits non-zero if the outcome was not reached.
set -euo pipefail

target=${1:-}
out=${2:-}
if [ -z "$target" ] || [ -z "$out" ]; then
  echo "usage: $0 go|container OUT" >&2
  exit 64
fi
KILN=${KILN:-$(command -v kiln)}
rm -rf "$out"
mkdir -p "$out/home" "$out/steps"
out=$(cd "$out" && pwd)

# The operator's real environment must not leak in: a token, a key, a cache
# or a git identity would make the run look easier than a newcomer's.
real_docker_host=${DOCKER_HOST:-}
if [ -z "$real_docker_host" ] && [ -S "$HOME/.docker/run/docker.sock" ]; then
  real_docker_host=unix://$HOME/.docker/run/docker.sock
fi
gh_token=""
if [ -n "${GITHUB_REPO:-}" ]; then
  gh_token=$(gh auth token)
fi
for v in $(env | sed -n -e 's/^\(KILN_[A-Z_]*\)=.*/\1/p' -e 's/^\(COSIGN_[A-Z_]*\)=.*/\1/p'); do
  unset "$v"
done
unset GITHUB_TOKEN GH_TOKEN
export HOME=$out/home
export GIT_CONFIG_NOSYSTEM=1
export KILN_SLOT_DIR=$out/home/slots    # never wait on, or block, a real box's slot
[ -n "$real_docker_host" ] && export DOCKER_HOST=$real_docker_host
kiln_dir=$(dirname "$KILN")
export PATH="$kiln_dir:$PATH"

git config --global user.name "Onboarding Tester"
git config --global user.email "tester@example.invalid"
git config --global init.defaultBranch main

n=0
step() {
  local name=$1; shift
  n=$((n + 1))
  local log; log=$(printf '%s/steps/%02d-%s.log' "$out" "$n" "$name")
  local t0; t0=$(date +%s)
  if "$@" >"$log" 2>&1; then
    printf '%-28s %4ss ok\n' "$name" "$(( $(date +%s) - t0 ))" | tee -a "$out/result"
  else
    local rc=$?
    printf '%-28s %4ss FAILED (exit %s, see %s)\n' "$name" "$(( $(date +%s) - t0 ))" "$rc" "$log" | tee -a "$out/result"
    exit 1
  fi
}

# --- the application: not timed -------------------------------------------
cd "$out"
if [ -n "${GITHUB_REPO:-}" ]; then
  # A box needs a STORED git credential, not one in the environment: a
  # same-repository pull request's gate runs with GH_TOKEN and SSH_AUTH_SOCK
  # scrubbed, and warden still has to push its note. credential-store is the
  # plainest stored form; git writes the file 0600 in the throwaway HOME, it
  # is removed on exit, and the token is never printed or put in a URL.
  export GH_TOKEN=$gh_token
  git config --global credential.helper store
  # git credential reads one key=value per line, ended by a blank line.
  printf '%s\n' \
    "protocol=https" \
    "host=github.com" \
    "username=x-access-token" \
    "password=$gh_token" \
    "" | git credential approve
  trap 'rm -f "$HOME/.git-credentials"' EXIT
  git init -q app
  git -C app remote add origin "https://github.com/${GITHUB_REPO}.git"
else
  git init -q --bare remote.git
  git clone -q remote.git app 2>/dev/null
fi
cd app

if [ "$target" = go ]; then
  go mod init example.com/svc >/dev/null 2>&1
  mkdir -p cmd/svc
  cat >cmd/svc/main.go <<'EOF'
package main

import (
	"fmt"
	"net/http"
)

// Greeting is what the service answers with.
func Greeting(name string) string { return "hello, " + name }

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, Greeting("world")) })
	_ = http.ListenAndServe(":8080", nil)
}
EOF
  cat >cmd/svc/main_test.go <<'EOF'
package main

import "testing"

func TestGreeting(t *testing.T) {
	if got := Greeting("kiln"); got != "hello, kiln" {
		t.Fatalf("got %q", got)
	}
}
EOF
else
  [ -n "${SIGSTORE_DIR:-}" ] || { echo "container target needs SIGSTORE_DIR" >&2; exit 64; }
  cat >package.json <<'EOF'
{
  "name": "app",
  "version": "1.0.0",
  "private": true,
  "type": "module",
  "scripts": { "start": "node server.js", "test": "node --test" },
  "dependencies": { "pg": "^8.16.0" }
}
EOF
  cat >server.js <<'EOF'
import http from "node:http";
import pg from "pg";

export async function visits(client) {
  await client.query("CREATE TABLE IF NOT EXISTS visits (at timestamptz DEFAULT now())");
  await client.query("INSERT INTO visits DEFAULT VALUES");
  const { rows } = await client.query("SELECT count(*)::int AS n FROM visits");
  return rows[0].n;
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const pool = new pg.Pool();
  http.createServer(async (_req, res) => {
    const client = await pool.connect();
    try { res.end(`visits: ${await visits(client)}\n`); } finally { client.release(); }
  }).listen(8080);
}
EOF
  cat >server.test.js <<'EOF'
import { test } from "node:test";
import assert from "node:assert/strict";
import pg from "pg";
import { visits } from "./server.js";

test("counts visits in postgres", async () => {
  const client = new pg.Client({
    host: process.env.KILN_SERVICE_POSTGRES_HOST ?? "127.0.0.1",
    port: Number(process.env.KILN_SERVICE_POSTGRES_PORT ?? 5432),
    user: "postgres", database: "postgres",
  });
  await client.connect();
  try {
    const first = await visits(client);
    assert.equal(await visits(client), first + 1);
  } finally { await client.end(); }
});
EOF
  cat >Dockerfile <<'EOF'
FROM node:22-alpine
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund
COPY server.js ./
USER node
CMD ["node", "server.js"]
EOF
  printf 'node_modules/\n' >.gitignore
  npm install --no-audit --no-fund >/dev/null 2>&1
fi
git add -A
git commit -qm "feat: the application"
git push -q origin HEAD:main 2>/dev/null || git push -q origin main

# --- the README path: timed ------------------------------------------------
start=$(date +%s)
echo "kiln $("$KILN" version)" >"$out/versions"
{ warden version 2>&1 | tail -1; cosign version 2>&1 | grep GitVersion; docker version --format 'docker {{.Server.Version}}'; go version; node --version 2>/dev/null || true; sw_vers 2>/dev/null | tr '\n' ' '; echo; } >>"$out/versions"

step warden-init warden init
step kiln-init "$KILN" init

if [ "$target" = container ]; then
  # The two edits a newcomer makes by hand, both documented: the image name
  # (init could not read one from a local remote) and the database the tests
  # need (configuration.md, services).
  step set-image sed -i.bak "s#^\(    image: \).*#\1${KILN_E2E_REGISTRY:-localhost:5577}/onboarding-app#" .kiln.yaml
  rm -f .kiln.yaml.bak
  step add-service sh -c 'cat >>.kiln.yaml <<EOF

services:
  postgres:
    image: postgres:16-alpine
    port: 5432
    env:
      POSTGRES_HOST_AUTH_METHOD: trust
    ready: pg_isready -U postgres
EOF'
  # shellcheck disable=SC2016 # expanded by the child shell
  step cosign-key sh -c 'cd "$HOME" && COSIGN_PASSWORD= cosign generate-key-pair'
  export KILN_COSIGN_KEY=$HOME/cosign.key COSIGN_PASSWORD=
  # shellcheck disable=SC1091
  . "$SIGSTORE_DIR/env"
fi

step kiln-doctor "$KILN" doctor
git add -A
# The developer's own pre-push hook needs a database too; give it one the
# way a developer would, on a port of its own.
if [ "$target" = container ]; then
  docker rm -f onboarding-dev-pg >/dev/null 2>&1 || true
  docker run -d --name onboarding-dev-pg -e POSTGRES_HOST_AUTH_METHOD=trust \
    -p 127.0.0.1:55432:5432 postgres:16-alpine >/dev/null
  trap 'docker rm -f onboarding-dev-pg >/dev/null 2>&1 || true' EXIT
  for _ in $(seq 1 30); do docker exec onboarding-dev-pg pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done
  export KILN_SERVICE_POSTGRES_PORT=55432
fi
step commit git commit -qm "ci: warden gate and kiln pipeline"
step push-main git push -q origin main
unset KILN_SERVICE_POSTGRES_PORT

if [ "$target" = go ]; then
  git checkout -qb feat/greeting
  sed -i.bak 's/hello, /hello there, /; s/"hello, kiln"/"hello there, kiln"/' cmd/svc/main.go cmd/svc/main_test.go
  rm -f cmd/svc/*.bak
  step commit-change git commit -qam "feat: friendlier greeting"
  step push-branch git push -q origin feat/greeting
  if [ -n "${GITHUB_REPO:-}" ]; then
    step open-pr gh pr create --repo "$GITHUB_REPO" --head feat/greeting --title "feat: friendlier greeting" --body "onboarding measurement"
    export GITHUB_TOKEN=$gh_token
    pr=$(gh pr view --repo "$GITHUB_REPO" feat/greeting --json number --jq .number)
    step kiln-prove-pr "$KILN" run --sha HEAD --event pull_request --ref "refs/pull/$pr/head"
    step check-on-pr sh -c "gh api repos/$GITHUB_REPO/commits/\$(git rev-parse HEAD)/status --jq '.statuses[] | select(.context==\"Kiln / Prove\") | .state' | grep -qx success"
  else
    step kiln-prove-pr "$KILN" run --sha HEAD --event pull_request --ref refs/heads/feat/greeting
  fi
else
  step kiln-publish "$KILN" run --sha HEAD --event push --ref refs/heads/main
  ref=$("$KILN" status | sed -n 's/^digest *//p')
  image=$(sed -n 's/^    image: //p' .kiln.yaml | head -1)
  step cosign-verify cosign verify --key "$HOME/cosign.pub" --trusted-root "$KILN_COSIGN_TRUSTED_ROOT" "$image@$ref"
  step cosign-verify-provenance cosign verify-attestation --key "$HOME/cosign.pub" \
    --trusted-root "$KILN_COSIGN_TRUSTED_ROOT" --type https://slsa.dev/provenance/v1 "$image@$ref"
fi

total=$(( $(date +%s) - start ))
printf '%-28s %4ss\n' TOTAL "$total" | tee -a "$out/result"

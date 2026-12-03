#!/usr/bin/env bash
# Build everything and run every test against disposable databases and fake command-line
# programs. Uses the compose project daftpunk-test (Postgres 5449, Redis 6399) and a smoke-test
# server on 127.0.0.1:8099, so it never touches the real server, its data, or its ports.
#   KEEP_TEST_DB=1 scripts/test.sh   leave the test containers running afterwards
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
cd "$root"

compose=(docker compose -f deploy/docker-compose.test.yml)
cleanup() {
  [[ -n "${smoke_pid:-}" ]] && kill "$smoke_pid" 2>/dev/null || true
  if [[ "${KEEP_TEST_DB:-0}" != "1" ]]; then "${compose[@]}" down -v >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

echo "==> starting disposable Postgres and Redis"
"${compose[@]}" up -d --wait >/dev/null

export DAFTPUNK_TEST_DATABASE_URL="postgres://daftpunk:daftpunk@127.0.0.1:5449/daftpunk?sslmode=disable"
export DAFTPUNK_TEST_REDIS_URL="redis://127.0.0.1:6399/0"

echo "==> generating code"
"$GO" generate ./...

echo "==> vet"
"$GO" vet ./...

echo "==> tests"
"$GO" test -count=1 ./...

echo "==> web"
scripts/web.sh --check

echo "==> building"
mkdir -p bin
"$GO" build -o bin/daftpunk ./cmd/daftpunk

echo "==> smoke test on 127.0.0.1:8099"
smoke_db="bb_smoke_$$"
psql "$DAFTPUNK_TEST_DATABASE_URL" -qc "CREATE DATABASE $smoke_db" >/dev/null
smoke_log="$(mktemp)"
DAFTPUNK_ENV_FILE=/dev/null \
DAFTPUNK_ADDR=127.0.0.1:8099 \
DAFTPUNK_DATABASE_URL="postgres://daftpunk:daftpunk@127.0.0.1:5449/$smoke_db?sslmode=disable" \
DAFTPUNK_REDIS_URL="$DAFTPUNK_TEST_REDIS_URL" \
DAFTPUNK_MCP_API_KEY=smoke-key \
DAFTPUNK_DATA_DIR="$(mktemp -d)" \
DAFTPUNK_CLAUDE_PROJECTS_DIR="$(mktemp -d)" \
DAFTPUNK_CLAUDE_BIN="$root/testdata/fakebin/claude" \
DAFTPUNK_SKIP_GH_CHECK=true \
  scripts/with-env.sh bin/daftpunk >"$smoke_log" 2>&1 &
smoke_pid=$!
for _ in $(seq 1 50); do curl -sf http://127.0.0.1:8099/healthz >/dev/null && break; sleep 0.2; done

check() { # name, expected status, curl args...
  local name="$1" want="$2"; shift 2
  local got; got="$(curl -s -o /dev/null -w '%{http_code}' "$@")"
  if [[ "$got" != "$want" ]]; then echo "FAIL $name: got $got, want $want"; cat "$smoke_log"; exit 1; fi
  echo "  ok  $name ($got)"
}
check "healthz" 200 http://127.0.0.1:8099/healthz
check "readyz" 200 http://127.0.0.1:8099/readyz
check "settings" 200 http://127.0.0.1:8099/api/v1/settings
check "foreign host rejected" 403 -H 'Host: evil.example' http://127.0.0.1:8099/healthz
check "mcp needs key" 401 http://127.0.0.1:8099/mcp
check "metrics" 200 http://127.0.0.1:8099/metrics

# A second server against the same database must refuse to start (exit code 3).
set +e
DAFTPUNK_ENV_FILE=/dev/null DAFTPUNK_ADDR=127.0.0.1:8098 \
DAFTPUNK_DATABASE_URL="postgres://daftpunk:daftpunk@127.0.0.1:5449/$smoke_db?sslmode=disable" \
DAFTPUNK_REDIS_URL="$DAFTPUNK_TEST_REDIS_URL" DAFTPUNK_MCP_API_KEY=smoke-key DAFTPUNK_SKIP_GH_CHECK=true \
  scripts/with-env.sh bin/daftpunk >/dev/null 2>&1
code=$?
set -e
if [[ "$code" != "3" ]]; then echo "FAIL second server: exit $code, want 3"; exit 1; fi
echo "  ok  second server refused (exit 3)"

echo "==> all checks passed"

#!/usr/bin/env bash
# Build the web application into web/dist, which the server serves at /. Installs dependencies
# from the lockfile when they are missing, regenerates the TypeScript API types from
# api/openapi.yaml, then type-checks and builds.
#   scripts/web.sh --check   also fail if the committed API types were out of date
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../web"
command -v npm >/dev/null || { echo "web: npm is not installed; skipping the web build" >&2; exit 0; }
[[ -d node_modules ]] || npm ci --no-audit --no-fund
before="$(shasum src/api/schema.d.ts 2>/dev/null || true)"
npm run --silent gen >/dev/null
if [[ "${1:-}" == "--check" && "$before" != "$(shasum src/api/schema.d.ts)" ]]; then
  echo "web: src/api/schema.d.ts was out of date with api/openapi.yaml; it has been regenerated, commit it" >&2
  exit 1
fi
npm run --silent build

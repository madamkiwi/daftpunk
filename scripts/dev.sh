#!/usr/bin/env bash
# Start the daftpunk compose project (Postgres and Redis), then run the server with the loaded
# configuration. Ports come from DAFTPUNK_PG_PORT and DAFTPUNK_REDIS_PORT (defaults 5439 and 6389);
# set them in .env if another stack already uses those ports, and update the URLs to match.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
cd "$root"

scripts/with-env.sh docker compose -f deploy/docker-compose.yml up -d --wait
exec scripts/with-env.sh "$GO" run ./cmd/daftpunk

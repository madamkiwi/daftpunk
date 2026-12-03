#!/usr/bin/env bash
# Configuration loader. Usage:
#   scripts/with-env.sh <command> [args...]   run a command with the loaded environment
#   scripts/with-env.sh --print               print the loaded configuration with secrets masked
#
# Order of precedence: values already in the process environment, then .env, then the defaults
# in config/env.schema. Fails when a required value is still empty.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
schema="$root/config/env.schema"
envfile="${DAFTPUNK_ENV_FILE:-$root/.env}"

# Load .env without overriding variables that are already set in the environment.
if [[ -f "$envfile" ]]; then
  while IFS= read -r line || [[ -n "$line" ]]; do
    [[ -z "$line" || "$line" == \#* ]] && continue
    key="${line%%=*}"
    value="${line#*=}"
    value="${value%\"}"; value="${value#\"}"
    if [[ -z "${!key+x}" ]]; then
      export "$key=$value"
    fi
  done < "$envfile"
fi

missing=()
names=()
secrets=()
while IFS='|' read -r name default flags _desc; do
  [[ -z "$name" || "$name" == \#* ]] && continue
  names+=("$name")
  if [[ -z "${!name:-}" && -n "$default" ]]; then
    export "$name=$(eval echo "\"$default\"")"
  fi
  if [[ ",$flags," == *",required,"* && -z "${!name:-}" ]]; then
    missing+=("$name")
  fi
  if [[ ",$flags," == *",secret,"* ]]; then
    secrets+=("$name")
  fi
done < "$schema"

if (( ${#missing[@]} > 0 )); then
  echo "daftpunk: missing required configuration: ${missing[*]}" >&2
  echo "daftpunk: set them in $envfile or the environment (see config/env.schema)" >&2
  exit 1
fi

if [[ "${1:-}" == "--print" ]]; then
  for name in "${names[@]}"; do
    value="${!name:-}"
    for s in "${secrets[@]}"; do
      if [[ "$s" == "$name" && -n "$value" ]]; then value="********"; fi
    done
    printf '%s=%s\n' "$name" "$value"
  done
  exit 0
fi

exec "$@"

#!/usr/bin/env bash
# Shared helpers for the Daftpunk scripts. Source it; do not run it.

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# Daftpunk needs Go 1.25 or newer. Use the go on the path when it is new enough, otherwise the
# newest toolchain installed under ~/sdk (as `go install golang.org/dl/goX.Y.Z` puts them).
pick_go() {
  local v
  if command -v go >/dev/null 2>&1; then
    v="$(go env GOVERSION 2>/dev/null | sed 's/^go//')"
    if [[ "$(printf '%s\n1.25\n' "$v" | sort -V | head -1)" == "1.25" ]]; then
      echo "go"; return
    fi
  fi
  local sdk
  sdk="$(ls -d "$HOME"/sdk/go1.* 2>/dev/null | sort -V | tail -1)"
  if [[ -n "$sdk" && -x "$sdk/bin/go" ]]; then
    echo "$sdk/bin/go"; return
  fi
  echo "daftpunk: Go 1.25 or newer is required (found ${v:-none})" >&2
  return 1
}

GO="$(pick_go)"
export PATH="$(dirname "$(command -v "$GO")"):$PATH"
# Daftpunk has no C dependencies; building without cgo also avoids needing Xcode on macOS.
export CGO_ENABLED="${CGO_ENABLED:-0}"

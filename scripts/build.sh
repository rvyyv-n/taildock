#!/usr/bin/env bash
set -euo pipefail

SLIM=0
INSTALL=0
OUT_DIR="dist"

for arg in "$@"; do
  case "$arg" in
    --slim) SLIM=1 ;;
    --install) INSTALL=1 ;;
    *)
      echo "Unknown option: $arg" >&2
      echo "Usage: $0 [--slim] [--install]" >&2
      exit 2
      ;;
  esac
done

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

export CGO_ENABLED=0

ARGS=(build -trimpath)
if [[ "$SLIM" -eq 1 ]]; then
  TAGS_CSV="$(paste -sd, scripts/slim-tags.txt)"
  ARGS+=(-tags "$TAGS_CSV" -ldflags="-s -w")
fi

if [[ "$INSTALL" -eq 1 ]]; then
  mkdir -p "$HOME/.local/bin"
  TARGET="$HOME/.local/bin/taildock"
else
  mkdir -p "$REPO_ROOT/$OUT_DIR"
  TARGET="$REPO_ROOT/$OUT_DIR/taildock"
fi

ARGS+=(-o "$TARGET" ./cmd/taildock)

echo "Building taildock -> $TARGET"
go "${ARGS[@]}"
ls -lh "$TARGET"

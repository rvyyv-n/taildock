#!/usr/bin/env bash
# Build the full matrix on Linux. This script never publishes anything.
set -euo pipefail
cd "$(dirname "$0")/.."

export CGO_ENABLED=0
tags=$(paste -sd, scripts/slim-tags.txt)
out=dist/dev
mkdir -p "$out"
summary=${GITHUB_STEP_SUMMARY:-/dev/null}
printf '| Target | Bytes | MiB |\n|---|---:|---:|\n' | tee -a "$summary"

for os in windows linux darwin; do
  suffix=
  warn_mib=22
  case "$os" in
    windows) suffix=.exe ;;
    linux) warn_mib=28 ;;
  esac
  for arch in amd64 arm64; do
    file="$out/taildock-$os-$arch$suffix"
    GOOS="$os" GOARCH="$arch" go build -trimpath -buildvcs=false -tags "$tags" \
      -ldflags="-s -w" -o "$file" ./cmd/taildock
    bytes=$(stat -c %s "$file")
    mib=$(awk -v n="$bytes" 'BEGIN {printf "%.2f", n / 1048576}')
    printf '| %s/%s | %s | %s |\n' "$os" "$arch" "$bytes" "$mib" | tee -a "$summary"
    if ((bytes > warn_mib * 1048576)); then
      echo "::warning::$os/$arch is $mib MiB (above $warn_mib MiB). Check dependencies and slim tags."
    fi
  done
done

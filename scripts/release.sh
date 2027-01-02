#!/usr/bin/env bash
# Build the full matrix on Linux. This script never publishes anything.
set -euo pipefail
cd "$(dirname "$0")/.."

export CGO_ENABLED=0 LC_ALL=C
tags=$(paste -sd, scripts/slim-tags.txt)
version=${1-dev}
number='(0|[1-9][0-9]*)'
if (( $# > 1 )) || [[ $version != dev && ! $version =~ ^v${number}\.${number}\.${number}$ ]]; then
  echo "Usage: bash scripts/release.sh [dev|vMAJOR.MINOR.PATCH]" >&2
  exit 2
fi
revision=$(git rev-parse HEAD)
if [[ $version != dev && -n $(git status --porcelain) ]]; then
  echo "Use a clean checkout to build a versioned release." >&2
  exit 1
fi
mkdir -p dist
target="dist/$version"
if [[ -e $target || -L $target ]]; then
  echo "$target already exists. Move it aside before rebuilding." >&2
  exit 1
fi
out=$(mktemp -d dist/.release.XXXXXXXX)
trap 'rm -rf -- "$out"' EXIT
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
      -ldflags="-s -w -X main.version=$version -X main.revision=$revision" -o "$file" ./cmd/taildock
    bytes=$(stat -c %s "$file")
    mib=$(awk -v n="$bytes" 'BEGIN {printf "%.2f", n / 1048576}')
    printf '| %s/%s | %s | %s |\n' "$os" "$arch" "$bytes" "$mib" | tee -a "$summary"
    if ((bytes > warn_mib * 1048576)); then
      echo "::warning::$os/$arch is $mib MiB (above $warn_mib MiB). Check dependencies and slim tags."
    fi
  done
done

(
  cd "$out"
  sha256sum taildock-* > SHA256SUMS
  sha256sum --check --strict SHA256SUMS
)
mv -T "$out" "$target"
trap - EXIT
echo "Verified release files in $target"

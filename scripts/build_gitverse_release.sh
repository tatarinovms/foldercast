#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 || -z ${1:-} || ! ${2:-} =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
  echo "Usage: $0 OUTPUT_DIR MAJOR.MINOR.PATCH" >&2
  exit 2
fi

output=$1
version=$2
[[ $output = /* ]] || output=$PWD/$output
cd -- "$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)"

commit=$(git rev-parse --short=12 HEAD)
build_date=$(git show -s --format=%cI HEAD)

# Require a fresh output directory so no existing files can be overwritten.
mkdir -p -- "$(dirname -- "$output")"
mkdir -- "$output"
output=$(CDPATH='' cd -- "$output" && pwd -P)
stage=$(mktemp -d "$output/.build.XXXXXXXX")
cleanup() {
  rm -rf -- "$stage"
}
trap cleanup EXIT

cp -- README.md LICENSE CONTRIBUTING.md CODE_OF_CONDUCT.md SECURITY.md config.example.yaml "$stage/"
mkdir -p -- "$stage/licenses" "$stage/docs" "$stage/packaging/systemd" "$stage/packaging/sysusers"
cp -- assets/fonts/LICENSE-DejaVu.txt assets/fonts/AUTHORS-DejaVu.txt "$stage/licenses/"
cp -- docs/rest-api.md "$stage/docs/"
cp -- packaging/systemd/foldercast.service "$stage/packaging/systemd/"
cp -- packaging/sysusers/foldercast.conf "$stage/packaging/sysusers/"

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$@"
  else
    shasum -a 256 "$@"
  fi
}

assets=()
build_archive() {
  local goarch=$1 goarm=$2 suffix=$3
  local archive="folder-radio_${version}_linux_${suffix}.tar.gz"
  local -a build_env=(CGO_ENABLED=0 GOOS=linux GOARCH="$goarch")
  if [[ -n $goarm ]]; then
    build_env+=(GOARM="$goarm")
  fi
  env "${build_env[@]}" go build -mod=readonly -trimpath \
    -ldflags "-s -w -X main.version=$version -X main.commit=$commit -X main.date=$build_date" \
    -o "$stage/folder-radio" ./cmd/radio
  tar -czf "$output/$archive" -C "$stage" folder-radio README.md LICENSE CONTRIBUTING.md CODE_OF_CONDUCT.md SECURITY.md config.example.yaml licenses docs packaging
  assets+=("$archive")
}

build_archive amd64 "" amd64
build_archive arm64 "" arm64
build_archive arm 6 armv6
build_archive arm 7 armv7

(cd -- "$output" && sha256_file "${assets[@]}" > checksums.txt)
printf 'Build artifacts: %s\n' "$output"

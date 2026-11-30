#!/usr/bin/env bash
# Builds the fork's command-line proxy for Linux and Windows.
#
# Usage: ./build.sh [all|linux|windows]
# Output goes to dist/ (override with OUT_DIR).
#
# Linux needs a C toolchain: outline-sdk's unix CNAME resolver (pulled in by
# radiance) is cgo-only, so CGO_ENABLED=0 cannot link a Linux binary. Windows
# uses the pure-Go resolver path and builds with cgo disabled.
set -euo pipefail

cd "$(dirname "$0")"

GO_TAGS="${GO_TAGS:-with_gvisor,with_quic,with_wireguard,with_utls,with_grpc,novpn}"
PKG="./cmd/lantern-proxy"
OUT_DIR="${OUT_DIR:-dist}"
VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"

case "${1:-all}" in
  all)     targets=("linux/amd64" "linux/arm64" "windows/amd64" "windows/arm64") ;;
  linux)   targets=("linux/amd64" "linux/arm64") ;;
  windows) targets=("windows/amd64" "windows/arm64") ;;
  *)
    echo "usage: $0 [all|linux|windows]" >&2
    exit 2
    ;;
esac

mkdir -p "$OUT_DIR"

build_target() {
  local os="$1" arch="$2"
  local cgo=0
  local -a env=(GOOS="$os" GOARCH="$arch")

  if [ "$os" = "linux" ]; then
    cgo=1
    local cc cxx
    case "$arch" in
      amd64) cc="${CC:-gcc}"; cxx="${CXX:-g++}" ;;
      arm64) cc="${CC:-aarch64-linux-gnu-gcc}"; cxx="${CXX:-aarch64-linux-gnu-g++}" ;;
      *)
        echo "skipping ${os}/${arch}: unsupported architecture"
        return 0
        ;;
    esac
    if ! command -v "$cc" >/dev/null 2>&1; then
      echo "skipping ${os}/${arch}: cgo needs a C compiler (${cc} not found)"
      return 0
    fi
    # cgo also links the C objects with a C++ driver, which defaults to the
    # host compiler unless CXX is set alongside CC.
    if ! command -v "$cxx" >/dev/null 2>&1; then
      echo "skipping ${os}/${arch}: cgo needs a C++ compiler (${cxx} not found)"
      return 0
    fi
    env+=(CC="$cc" CXX="$cxx")
  fi

  local ext=""
  if [ "$os" = "windows" ]; then
    ext=".exe"
  fi
  local name="lantern-proxy-${os}-${arch}${ext}"

  echo "==> building ${name}"
  env CGO_ENABLED="$cgo" "${env[@]}" \
    go build -tags "$GO_TAGS" -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o "${OUT_DIR}/${name}" "$PKG"
}

for target in "${targets[@]}"; do
  build_target "${target%/*}" "${target#*/}"
done

echo
ls -lh "$OUT_DIR"

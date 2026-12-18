#!/bin/sh
set -eu
cd "$(dirname "$0")/../daemon"
out=../build/cross-device
mkdir -p "$out"
for os in darwin linux windows; do
  for arch in amd64 arm64; do
    name=clipsync-$os-$arch
    if [ "$os" = windows ]; then name=$name.exe; fi
    echo "Building $name"
    cgo=0
    flags=""
    if [ "$os" = darwin ]; then
      cgo=1
      case "$arch" in amd64) flags="-arch x86_64" ;; arm64) flags="-arch arm64" ;; esac
    fi
    CGO_CFLAGS="$flags" CGO_LDFLAGS="$flags" CGO_ENABLED=$cgo GOOS=$os GOARCH=$arch go build -trimpath -ldflags="-s -w" -o "$out/$name" .
  done
done
cp ../docs/cross-device.md ../LICENSE "$out/"
cd "$out"
shasum -a 256 clipsync-* > SHA256SUMS

#!/bin/sh
set -eu
cd "$(dirname "$0")"
: "${YAM_PROFILES:?set YAM_PROFILES to the YAM platforms directory}"
version=$(awk '/^version:/ {print $2}' yam.yaml)
out=dist/$version
mkdir -p "$out" build
# Go can reuse an existing output by build ID, even after UPX packs it.
# Always build into a fresh location and publish only the checked ELF.
stage=$(mktemp -d build/.pack.XXXXXX)
trap 'rm -f "$stage/music-light"; rmdir "$stage"' EXIT
for pair in 'arm64 aarch64-unknown-linux-musl' 'arm armv7-unknown-linux-musleabihf'; do
    set -- $pair
    mkdir -p "build/$2"
    binary="$stage/music-light"
    CGO_ENABLED=0 GOOS=linux GOARCH=$1 GOARM=7 go build -trimpath -buildvcs=false -ldflags='-s -w' -o "$binary" .
    upx --best --lzma "$binary"
    upx -t "$binary"
    mv "$binary" "build/$2/music-light"
done
for model in $(sed -n 's/^targets: \[\(.*\)\]/\1/p' yam.yaml | tr -d '\",'); do
    yam-publish check --source . --platform "$model" --profiles "$YAM_PROFILES"
    yam-publish pack --source . --platform "$model" --profiles "$YAM_PROFILES" --output "$out/music-light-$version-$model.yampkg"
done
(cd "$out" && sha256sum ./*.yampkg > SHA256SUMS)

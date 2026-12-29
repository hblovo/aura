#!/usr/bin/env bash
# 在目标平台构建独立的 Aura 与 Magpie，随包保留上游许可及版本信息。
set -euo pipefail
cd "$(dirname "$0")/.."
version=0.1.5140
commit=eebdfd7ad8e671a03d81359c3def118a09dd2228
sha=9338f194b7e5ee21c9aae94835df078455e86ee238ee60fb5dafa0b3f0458831
name=aura-$(go env GOOS)-$(go env GOARCH)
mkdir -p dist
tmp=$(mktemp -d "$PWD/dist/.bundle.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
pkg="$tmp/$name"
mkdir -p "$pkg/libexec" "$pkg/licenses/magpie" "$tmp/source"
archive=${MAGPIE_ARCHIVE:-"$tmp/source.tar.gz"}
if [[ -z ${MAGPIE_ARCHIVE:-} ]]; then
  curl -fsSL --retry 3 "https://codeload.github.com/yetone/magpie/tar.gz/$commit" -o "$archive"
fi
printf '%s  %s\n' "$sha" "$archive" | shasum -a 256 -c -
tar -xzf "$archive" --strip-components=1 -C "$tmp/source"
(
  cd "$tmp/source"
  CGO_ENABLED=0 go build -mod=readonly -buildvcs=false -tags nogui,grpcnotrace -trimpath \
    -ldflags "-s -w -X main.version=$version" -o "$pkg/libexec/magpie" .
  cp LICENSE THIRD_PARTY_NOTICES "$pkg/licenses/magpie/"
)
go build -mod=readonly -trimpath -ldflags '-s -w' -o "$pkg/aura" ./cmd/aura
cp LICENSE "$pkg/"
printf 'https://github.com/yetone/magpie\nversion=%s\ncommit=%s\narchive_sha256=%s\n' "$version" "$commit" "$sha" > "$pkg/licenses/magpie/version.txt"
(cd "$pkg" && shasum -a 256 aura libexec/magpie > SHA256SUMS)
tar -czf "$tmp/$name.tar.gz" -C "$tmp" "$name"
mv "$tmp/$name.tar.gz" dist/
printf 'dist/%s.tar.gz\n' "$name"

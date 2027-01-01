#!/usr/bin/env bash
# Builds the release archives and SHA256SUMS into dist/.
# Usage: scripts/build-release.sh v0.1.0
set -euo pipefail
cd "$(dirname "$0")/.."
tag=$1
version=${tag#v}
rm -rf dist
mkdir -p dist/stage

# Licences of everything compiled into the binary.
goroot=$(go env GOROOT)
notices=dist/stage/THIRD_PARTY_NOTICES
echo "coolinit includes the Go standard library and the modules below. Their source is at the named module paths." > "$notices"
{ echo; echo "==== Go standard library"; cat "$goroot/LICENSE" 2>/dev/null || cat "$goroot/../LICENSE"; } >> "$notices"
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' . | sort -u |
while read -r path ver dir; do
  { echo; echo "==== $path $ver"; find "$dir" -maxdepth 1 -type f \( -iname 'LICENSE*' -o -iname 'NOTICE*' -o -iname 'COPYING*' \) -exec cat {} +; } >> "$notices"
done

for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os=${target%/*} arch=${target#*/}
  name=coolinit_${version}_${os}_${arch}
  dir=dist/stage/$name
  mkdir -p "$dir"
  exe=coolinit
  [ "$os" = windows ] && exe=coolinit.exe
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$dir/$exe" .
  cp LICENSE README.md "$notices" "$dir/"
  if [ "$os" = windows ]; then
    (cd "$dir" && zip -qX "../../$name.zip" ./*)
  else
    tar -C "$dir" -czf "dist/$name.tar.gz" coolinit LICENSE README.md THIRD_PARTY_NOTICES
  fi
done
rm -r dist/stage
cd dist
if command -v sha256sum >/dev/null; then sha256sum coolinit_* > SHA256SUMS; else shasum -a 256 coolinit_* > SHA256SUMS; fi
cat SHA256SUMS

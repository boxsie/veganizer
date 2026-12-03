#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
mkdir -p dist
# names an earlier build left, and mac zips this one may not make again
rm -f dist/seat-windows-amd64.exe dist/seat-darwin-* dist/veganizer-mac*.zip

# seat, which is veganizer.exe on windows and veganizer.app on mac
VERSION=${VERSION:-$(git rev-parse --short HEAD)}
# windowsgui: a double-click opens no console
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -mod=vendor -trimpath -ldflags "-s -w -H=windowsgui -X main.version=$VERSION" -o dist/veganizer.exe ./cmd/seat
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=vendor -trimpath -ldflags "-s -w -X main.version=$VERSION" -o dist/seat-linux-amd64 ./cmd/seat

# the bare mac binaries aren't shipped, so they are built outside dist
work=$(mktemp -d "${TMPDIR:-/tmp}/veganizer-build.XXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -mod=vendor -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$work/arm64" ./cmd/seat
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -mod=vendor -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$work/amd64" ./cmd/seat

# app packs the mac binary $1 into dist/$2
app() {
	go run -mod=vendor ./cmd/macapp -exe "$1" -version "$VERSION" -out "dist/$2"
}
# one universal app where lipo can be found, otherwise one for each chip
if command -v lipo >/dev/null 2>&1; then
	lipo -create -output "$work/veganizer" "$work/arm64" "$work/amd64"
	app "$work/veganizer" veganizer-mac.zip
	zips='veganizer-mac.zip'
else
	app "$work/arm64" veganizer-mac-arm64.zip
	app "$work/amd64" veganizer-mac-amd64.zip
	zips='veganizer-mac-arm64.zip veganizer-mac-amd64.zip'
fi

# checksums of everything shipped, by bare name; macOS may only have shasum
if command -v sha256sum >/dev/null 2>&1; then
	sha256='sha256sum'
else
	sha256='shasum -a 256'
fi
# $zips is unquoted to give one name each
(cd dist && $sha256 veganizer.exe $zips seat-linux-amd64 >SHA256SUMS)

#!/bin/sh
# Installs veganizer: downloads this machine's file and SHA256SUMS and checks one
# against the other. On linux the file is the seat, and `<download> install` is
# run. On mac it is a zip of veganizer.app, which goes into ~/Applications.
# VEGANIZER_DL overrides where they come from.
#
# Everything is inside main, called on the last line, so that a copy of this
# script cut short under `curl | sh` runs nothing.

main() {
	set -eu
	base=${VEGANIZER_DL:-https://boxsie.co.uk/veganizer/dl}

	os=$(uname -s)
	arch=$(uname -m)
	# a Rosetta shell on an Apple-silicon mac says x86_64
	if [ "$os" = Darwin ] && [ "$arch" = x86_64 ] &&
		[ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
		arch=arm64
	fi
	case "$os $arch" in
	'Darwin arm64') chip=arm64 ;;
	'Darwin x86_64') chip=amd64 ;;
	'Linux x86_64') asset=seat-linux-amd64 ;;
	*)
		echo "veganizer: no seat binary for $os $arch" >&2
		exit 1
		;;
	esac

	tmp=$(mktemp -d "${TMPDIR:-/tmp}/veganizer.XXXXXX")
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 1' HUP INT TERM

	fetch() {
		curl -fsSL -o "$tmp/$1" "$base/$1"
	}
	# the checksum SHA256SUMS lists for a file, or nothing
	listed() {
		awk -v name="$1" '$2 == name || $2 == "*" name { print $1 }' "$tmp/SHA256SUMS"
	}
	# ends the script unless a downloaded file has the checksum listed for it
	check() {
		# macOS may only have shasum
		if command -v sha256sum >/dev/null 2>&1; then
			sha256='sha256sum'
		else
			sha256='shasum -a 256'
		fi
		want=$(listed "$1")
		got=$($sha256 <"$tmp/$1")
		got=${got%% *}
		if [ -z "$want" ] || [ "$got" != "$want" ]; then
			echo "veganizer: $1 does not match SHA256SUMS; nothing installed" >&2
			exit 1
		fi
	}

	if [ "$os" = Darwin ]; then
		# SHA256SUMS says which zips there are: one for both chips, or one each
		fetch SHA256SUMS
		asset=veganizer-mac.zip
		if [ -z "$(listed "$asset")" ]; then
			asset=veganizer-mac-$chip.zip
		fi
		fetch "$asset"
		check "$asset"

		unzip -q "$tmp/$asset" -d "$tmp/app"
		if [ ! -d "$tmp/app/veganizer.app" ]; then
			echo "veganizer: $asset holds no veganizer.app; nothing installed" >&2
			exit 1
		fi
		apps=${HOME:?}/Applications
		mkdir -p "$apps"
		rm -rf "$apps/veganizer.app"
		mv "$tmp/app/veganizer.app" "$apps/veganizer.app"
		echo 'open veganizer from Applications'
		return
	fi

	for file in "$asset" SHA256SUMS; do
		fetch "$file"
	done
	check "$asset"

	chmod +x "$tmp/$asset"
	# stdin may be the pipe this script came down
	"$tmp/$asset" install </dev/null
}

main

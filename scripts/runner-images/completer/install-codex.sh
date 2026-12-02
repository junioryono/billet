#!/bin/bash
# install-codex.sh: billet's installer of the codex component (#1151), OpenAI's Codex CLI,
# the second coding agent a workspace runs, run by the completer as a template step is.
#
# THE RELEASE AS OPENAI PUBLISHES IT, at the version and checksum
# $INSTALLER_SCRIPT_FOLDER/codex.pin holds: its first line `<version> <sha256 of the
# x86_64 musl archive>`, each after it `<arch> <sha256>`, the sums read from the
# release's assets on github.com/openai/codex. The archive holds one binary, named for
# its target, which is installed as codex.
#
# Verified before it is unpacked; an archive whose sum is not the pin's installs nothing.
# BILLET_CODEX_RELEASES and BILLET_COMPLETE_ROOT are for tests only.
set -euo pipefail

pin="${INSTALLER_SCRIPT_FOLDER:?the completer names its installers folder}/codex.pin"
releases=${BILLET_CODEX_RELEASES:-https://github.com/openai/codex/releases/download}
root=${BILLET_COMPLETE_ROOT:-}

version=$(awk 'NR==1{print $1}' "$pin")
case "$(uname -m)" in
x86_64)
	target=x86_64-unknown-linux-musl
	sum=$(awk 'NR==1{print $2}' "$pin")
	;;
aarch64 | arm64)
	target=aarch64-unknown-linux-musl
	sum=$(awk '$1=="aarch64"{print $2; exit}' "$pin")
	;;
*)
	echo "install-codex: no build is pinned for $(uname -m)" >&2
	exit 1
	;;
esac

if ! [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || ! [[ $sum =~ ^[0-9a-f]{64}$ ]]; then
	echo "install-codex: $pin does not pin a version and a sha256 for $target" >&2
	exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

archive=codex-$target.tar.gz
curl -fsSL --connect-timeout 20 --max-time 900 --retry 5 --retry-delay 5 --retry-all-errors \
	-o "$work/$archive" "$releases/rust-v$version/$archive"
echo "$sum  $work/$archive" | sha256sum -c -

# ONE BINARY, NAMED FOR ITS TARGET, AND NOTHING ELSE: an archive that holds more, or a link,
# installs nothing.
listing=$(tar -tzf "$work/$archive")
if [ "$listing" != "codex-$target" ]; then
	echo "install-codex: $archive holds something other than codex-$target alone" >&2
	exit 1
fi
# A REGULAR MEMBER BY ITS OWN TYPE, read before anything is extracted: a hard link to a
# file beside it would pass every test of what extraction left.
kind=$(tar -tvzf "$work/$archive")
if [ "${kind:0:1}" != - ]; then
	echo "install-codex: codex-$target in $archive is not a regular file" >&2
	exit 1
fi
mkdir "$work/out"
tar -xzf "$work/$archive" -C "$work/out" --no-same-owner "codex-$target"
if [ -L "$work/out/codex-$target" ] || [ ! -f "$work/out/codex-$target" ]; then
	echo "install-codex: codex-$target in $archive is not a regular file" >&2
	exit 1
fi

install -d -m 0755 "$root/usr/local/bin"
install -m 0755 "$work/out/codex-$target" "$root/usr/local/bin/codex"
echo "install-codex: installed codex $version for $target"

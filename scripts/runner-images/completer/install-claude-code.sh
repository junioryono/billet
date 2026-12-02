#!/bin/bash
# install-claude-code.sh: billet's installer of the claude-code component (#1151), the
# coding agent a workspace starts, run by the completer as a template step is.
#
# THE BINARY AS ANTHROPIC PUBLISHES IT, at the version and checksum
# $INSTALLER_SCRIPT_FOLDER/claude-code.pin holds: its first line `<version> <sha256 of
# the linux-x64 binary>`, each after it `<platform> <sha256>`, the sums read from that
# version's manifest.json. Unmodified, as its terms require
# (code.claude.com/docs/en/legal-and-compliance, read 2026-12-02), and never updated in
# place: the image's managed settings turn its updater off.
#
# Verified before it is installed; a download whose sum is not the pin's installs
# nothing. BILLET_CLAUDE_CODE_RELEASES and BILLET_COMPLETE_ROOT are for tests only.
set -euo pipefail

pin="${INSTALLER_SCRIPT_FOLDER:?the completer names its installers folder}/claude-code.pin"
releases=${BILLET_CLAUDE_CODE_RELEASES:-https://downloads.claude.ai/claude-code-releases}
root=${BILLET_COMPLETE_ROOT:-}

version=$(awk 'NR==1{print $1}' "$pin")
case "$(uname -m)" in
x86_64)
	platform=linux-x64
	sum=$(awk 'NR==1{print $2}' "$pin")
	;;
aarch64 | arm64)
	platform=linux-arm64
	sum=$(awk '$1=="linux-arm64"{print $2; exit}' "$pin")
	;;
*)
	echo "install-claude-code: no build is pinned for $(uname -m)" >&2
	exit 1
	;;
esac

if ! [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || ! [[ $sum =~ ^[0-9a-f]{64}$ ]]; then
	echo "install-claude-code: $pin does not pin a version and a sha256 for $platform" >&2
	exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

curl -fsSL --connect-timeout 20 --max-time 1800 --retry 5 --retry-delay 5 --retry-all-errors \
	-o "$work/claude" "$releases/$version/$platform/claude"
echo "$sum  $work/claude" | sha256sum -c -

install -d -m 0755 "$root/usr/local/bin"
install -m 0755 "$work/claude" "$root/usr/local/bin/claude"
echo "install-claude-code: installed claude-code $version for $platform"

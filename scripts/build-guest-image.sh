#!/usr/bin/env bash
#
# Build the guest image a Firecracker microVM boots, and publish it to Ceph.
#
# A SCRIPT RATHER THAN A `billet` SUBCOMMAND, unlike `billet ami`. That one has to
# drive an API — launch a builder instance, wait, snapshot it — which is a program.
# This one boots a filesystem under systemd-nspawn on the machine it is already on
# and runs GitHub's own build scripts in it, and a Go
# program wrapping those is a worse version of a shell script. `billet check` proves
# the result; nothing about building it needs to be in the binary.
#
# WHAT THE GUEST MUST DO, which is what every step below is for:
#
#   1. Boot from /dev/vda, which is a clone of this image.
#   2. Bring up eth0 and reach the metadata service at 169.254.169.254.
#   3. Read the runner registration from it — MMDS V2, so a session token first.
#   4. Export it as ACTIONS_RUNNER_INPUT_JITCONFIG and exec the tier's command.
#   5. Have Docker working, because that is most of what a CI job does.
#
# It is deliberately not idempotent about the pool: publishing makes a NEW snapshot
# rather than moving an existing one, because a generation a running job holds a clone
# of must not change underneath it.
set -euo pipefail

# ROOT'S HOME AND NO CALLER'S XDG DIRECTORIES. chroot keeps the environment, so
# every installer run inside the image writes its first-run state wherever these
# point, and a CI runner's point at /home/runner: an image built there shipped
# /home/runner/.config/NuGet owned by root, and every job whose tool creates
# ~/.config/<tool> failed with EACCES. HOME alone did not stop it; PowerShell's
# NuGet provider, which the toolcache's module installs reach, prefers
# XDG_CONFIG_HOME to HOME, which fits but was not measured. The ownership pass
# before step 6 is what holds whichever it was.
export HOME=/root
unset XDG_CONFIG_HOME XDG_CACHE_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_RUNTIME_DIR

# A FILE HOLDING A TOKEN GITHUB'S API ACCEPTS, READING PUBLIC DATA (optional;
# #993). GitHub's template resolves releases through the API, 60 calls an hour per
# address when anonymous, and a builder sharing its address was refused at step 60.
# A PATH, NEVER THE TOKEN: chroot keeps the environment, and a process's first
# environment stays readable in /proc whatever the shell unsets, so the token is
# only ever in files, the image's never.
GITHUB_API_TOKEN_FILE=${BILLET_GITHUB_API_TOKEN_FILE:-}

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)

# ONE PIN FOR EVERY IMAGE BILLET BUILDS, read from the file the Go code embeds.
# It was a shell default here and a constant in `billet ami`, so bumping the runner
# was two edits in two languages -- and doing one of them leaves a fleet where one
# backend is current and the other is not, found on the day GitHub stops queueing to
# the stale half.
PINNED_RUNNER_FILE="$SCRIPT_DIR/../internal/runnerrelease/pinned.txt"

# GITHUB'S OWN DECLARATION OF WHAT A RUNNER IMAGE CONTAINS, read by BOTH backends.
#
# GitHub does not publish the image its hosted runners boot -- runner-images is
# Packer source whose only builder targets Azure, and every release there carries
# one ~50KB JSON file. What it DOES publish is this: every apt package, toolcache
# entry, JDK, NDK and pinned tool version, machine-readable. So parity is a
# rebuild from a declaration rather than a copy of an artifact.
#
# READ HERE AND IN internal/runnerimages, FROM THE SAME FILE. Two hand-maintained
# package lists in two languages is the shape of the bug runnerrelease exists to
# prevent: a package added for one backend silently missing from the other, found
# on the day a workflow needs it.
TOOLSET_PIN="$SCRIPT_DIR/../internal/runnerimages/pinned.txt"

# THE GUEST'S MACHINE IS THE HOST'S (ADR-022): GitHub's scripts run in the base
# filesystem booted on this machine, so the base, the template's plan and toolset,
# the runner, billet's own build and the image's name are all chosen from it, here
# and together. An image of one machine with a runner or a userspace of the other
# boots and then fails when the agent execs the runner, inside a guest nobody has
# a console for. A machine billet builds no guest for is refused in need_tools.
MACHINE=$(uname -m)
case "$MACHINE" in
x86_64)
	SCOPE=guest-x64 PLAN_NAME=plan.json TOOLSET_NAME=toolset-2404.json TOOLSET_PIN_KEY=x64
	RUNNER_PLATFORM=linux-x64 GUEST_GOARCH=amd64 TOOLCACHE_ARCH=x64 BASE_ARCH=amd64
	IMAGE_NAME_DEFAULT=ubuntu-2404-x64
	APT_URIS="https://archive.ubuntu.com/ubuntu/ https://mirrors.edge.kernel.org/ubuntu/"
	;;
aarch64)
	SCOPE=guest-arm64 PLAN_NAME=plan-arm64.json TOOLSET_NAME=toolset-2404-arm64.json TOOLSET_PIN_KEY=arm64
	RUNNER_PLATFORM=linux-arm64 GUEST_GOARCH=arm64 TOOLCACHE_ARCH=arm64 BASE_ARCH=arm64
	IMAGE_NAME_DEFAULT=ubuntu-2404-arm64
	# ONE SITE, AS GITHUB'S configure-apt.sh SAYS OF 24.04 arm64: Ubuntu serves arm64
	# from ports.ubuntu.com alone. Measured 2026-11-04: archive.ubuntu.com answers 404
	# for binary-arm64, and mirrors.edge.kernel.org for ubuntu-ports.
	APT_URIS="https://ports.ubuntu.com/ubuntu-ports/"
	;;
*)
	SCOPE="" PLAN_NAME="" TOOLSET_NAME="" TOOLSET_PIN_KEY="" RUNNER_PLATFORM="" GUEST_GOARCH=""
	TOOLCACHE_ARCH="" BASE_ARCH="" IMAGE_NAME_DEFAULT="" APT_URIS=""
	;;
esac
TOOLSET_FILE="$SCRIPT_DIR/../internal/runnerimages/$TOOLSET_NAME"
PLAN_FILE="$SCRIPT_DIR/runner-images/$PLAN_NAME"

# TOOLCACHE_DIR IS NOT A CHOICE.
#
# The python builds from actions/python-versions are configured with
# `--enable-shared` and an RPATH pointing at this exact path, and their console
# scripts carry it as a hardcoded shebang. They are NOT relocatable: extracted
# anywhere else, `bin/python3` still loads its libraries from here, and every
# entry point in bin/ points at a path that does not exist. setup-python papers
# over half of that at runtime by exporting LD_LIBRARY_PATH and leaves the
# shebangs broken.
#
# It is also what github's own image uses, which is why every published tarball
# assumes it.
TOOLCACHE_DIR=/opt/hostedtoolcache

if [ -z "${RUNNER_VERSION:-}" ] && [ ! -r "$PINNED_RUNNER_FILE" ]; then
	echo "cannot read the pinned runner version at $PINNED_RUNNER_FILE, and RUNNER_VERSION" >&2
	echo "was not set; run this from a checkout, or say which release to install" >&2
	exit 1
fi

RUNNER_VERSION="${RUNNER_VERSION:-$(awk "NR==1{print \$1}" "$PINNED_RUNNER_FILE")}"
SUITE="${SUITE:-noble}"
# 81920MB, MEASURED: the runner-images build reported `contents: 53779M used,
# 22176M free of 81920M` on the image builder on 2026-09-28, the same within a few
# megabytes on three consecutive builds. That is GitHub's whole image, the Android
# SDK included (ADR-005, #209), plus billet's layer.
#
# THE DECLARED SIZE IS NOT THE USABLE SIZE: 53779 + 22176 is 75955, not 81920,
# because ext4's journal, inode tables and the 5% reserved-blocks default take
# about 7.3% off the top. A margin computed by subtracting content from the
# declaration overstates itself by about six gigabytes here.
#
# THE GUARD BELOW CANNOT CATCH AN OVERFLOW DURING AN INSTALL. It compares free
# space after the build, so a build that fills the filesystem part way fails in
# the step that overflowed, naming what it was writing. It still catches a build
# that finishes with no margin left, and it is what reports the measurement.
#
# OVER-SIZING IS CHEAP AND UNDER-SIZING IS NOT, which is why this is rounded up
# rather than fitted to the nearest block. The file is sparse, ext4 allocates only
# what is used, zstd compresses the unused remainder to nearly nothing, and RBD is
# thin-provisioned -- so unused space in the head costs approximately nothing at
# every stage, while a number too small fails an hour-long build at its last step.
# The asymmetry is entirely one way.
#
# It is still not free forever: every generation already published keeps its own
# size, so this should track the measurement rather than drift upward by habit.
SIZE_MB="${SIZE_MB:-81920}"

# MIN_FREE_MB is the build's own margin, checked against a MEASUREMENT.
#
# `SIZE_MB` is not derivable from anything in this script -- it depends on what
# the install steps actually put on disk, which is a fact about a build rather
# than about a configuration. So the build measures what it used, reports it, and
# refuses if the margin is gone, naming the number to raise SIZE_MB to. That is
# what keeps this file's constant a recorded measurement instead of a guess that
# happened to work, which is the rule the billet-config skill states about byte sizes.
MIN_FREE_MB="${MIN_FREE_MB:-512}"
IMAGE_POOL="${IMAGE_POOL:-billet-images}"
IMAGE_NAME="${IMAGE_NAME:-$IMAGE_NAME_DEFAULT}"
CEPH_USER="${CEPH_USER:-billet}"
WORK_DEFAULT=/var/tmp/billet-guest
WORK="${WORK:-$WORK_DEFAULT}"
PUBLISH="${PUBLISH:-yes}"

# HOW THE IMAGE IS BUILT (#250): from Ubuntu's own cloud root filesystem, running
# GitHub's runner-images template in it under systemd-nspawn, so parity with a
# hosted runner holds by construction and the difference is one reviewed file
# (scripts/runner-images/differences.tsv).

# PINNED, NOT "LATEST", for the reason internal/ops/images/ami.go gives about the AMI:
# an image is a thing you reproduce, and a build that silently tracked the newest
# release would make two runs of the same command produce different images — a
# difference that surfaces as a job failing on one generation and not another.
#
# THE CHECKSUM COMES FROM THE SAME LINE AS THE VERSION, because it is only true of
# that version. Held apart, a bump updates one of them: either the build fails its
# own integrity check, or -- worse -- the checksum is updated alone and the download
# is verified against a number belonging to a different release.
#
# ONE LINE PER PLATFORM: the first names the version and the linux-x64 tarball's
# sum, and each after it `<platform> <sha256>` for the same version, so this
# machine's tarball is verified against its own number.
if [ "$RUNNER_PLATFORM" = linux-x64 ]; then
	RUNNER_SHA256="${RUNNER_SHA256:-$(awk "NR==1{print \$2}" "$PINNED_RUNNER_FILE")}"
else
	RUNNER_SHA256="${RUNNER_SHA256:-$(awk -v p="$RUNNER_PLATFORM" 'NR>1 && $1==p{print $2; exit}' "$PINNED_RUNNER_FILE")}"
fi

if [ -n "$RUNNER_PLATFORM" ] && [ -z "$RUNNER_SHA256" ]; then
	echo "no checksum for runner $RUNNER_VERSION's $RUNNER_PLATFORM tarball in $PINNED_RUNNER_FILE;" >&2
	echo "its first line is '<version> <sha256 of the linux-x64 tarball>' and each after it" >&2
	echo "'<platform> <sha256>'" >&2
	exit 1
fi

# read_guest_contract reads the protocol version out of the agent that was
# installed, and refuses rather than returning an empty one.
#
# OUT OF THE INSTALLED AGENT, NOT RESTATED HERE. The agent is embedded in a QUOTED
# heredoc -- deliberately, so nothing in it is interpolated -- which means its
# `WANT_CONTRACT=` is a literal this script cannot otherwise see. A second copy
# here would drift silently, and the drift is invisible in the worst way: the
# manifest would advertise a contract the image does not speak, a node would
# accept the image on that basis, and its guests would boot and never report.
#
# A FUNCTION BECAUSE THE ORDERING IS THE BUG IT KEEPS HAVING. It reads through the
# mountpoint, so it must run before the unmount; inlined at the end of the build
# it silently became a read of an empty host directory when the filesystem moved
# to the start. As a function it can be driven by a test against a fixture.
# install_container_hook vendors GitHub's reference docker container hook into the
# image, verified against internal/guestassets/container-hook.pin, and installs
# billet's wrapper in front of it.
#
# THE PIN IS ONE LINE, VERSION AND SHA256, for the reason the runner's is: a
# checksum is only true of its version. The zip carries one file, index.js, which
# lands as upstream.js beside the wrapper the runner is pointed at.
#
# ITS NOTICES LAND BESIDE IT, because the image redistributes the hook and the zip
# carries none. internal/guestassets/container-hook.LICENSE is that project's
# LICENSE at the pinned tag, and container-hook.NOTICE reproduces the licenses of
# the npm packages the bundle was built from; a pin bump rewrites both.
#
# BILLET_SHARED_INSTALL_BEGIN: this function and install_cache_sudoers are also what
# the EC2 image runs, extracted from here by scripts.GuestImageBlock (ADR-024).
install_container_hook() {
	local rootfs=$1
	local pin="$SCRIPT_DIR/../internal/guestassets/container-hook.pin"
	local version sha256 zip
	version=$(awk 'NR==1{print $1}' "$pin")
	sha256=$(awk 'NR==1{print $2}' "$pin")
	if [ -z "$version" ] || [ -z "$sha256" ]; then
		echo "cannot read the container hook version and checksum from $pin" >&2
		exit 1
	fi
	zip="actions-runner-hooks-docker-$version.zip"
	curl -fsSL --http1.1 \
		--connect-timeout 20 --max-time 300 \
		--retry 5 --retry-delay 5 --retry-all-errors \
		-o "$WORK/$zip" \
		"https://github.com/actions/runner-container-hooks/releases/download/v$version/$zip"
	echo "$sha256  $WORK/$zip" | sha256sum -c -
	install -d -m 0755 "$rootfs/usr/local/lib/billet/container-hook"
	unzip -p "$WORK/$zip" index.js >"$rootfs/usr/local/lib/billet/container-hook/upstream.js"
	chmod 0644 "$rootfs/usr/local/lib/billet/container-hook/upstream.js"
	install -m 0644 "$SCRIPT_DIR/../internal/guestassets/container-hook.LICENSE" \
		"$rootfs/usr/local/lib/billet/container-hook/LICENSE"
	install -m 0644 "$SCRIPT_DIR/../internal/guestassets/container-hook.NOTICE" \
		"$rootfs/usr/local/lib/billet/container-hook/THIRD_PARTY_NOTICES"
	install -m 0644 "$SCRIPT_DIR/../internal/guestassets/container-hook.js" \
		"$rootfs/usr/local/lib/billet/container-hook/index.js"
	printf '%s\n' "$version" >"$rootfs/usr/local/lib/billet/container-hook/VERSION"
}
# BILLET_SHARED_INSTALL_END

# NOTICE_VERSION is the shape of a version this build puts into a license's URL: a
# toolcache directory the template's installer named, read back from the image.
NOTICE_VERSION='^[0-9]+\.[0-9]+\.[0-9]+([-+.][0-9A-Za-z.-]+)?$'

# plain_file succeeds when PATH is a non-empty regular file and not a symlink.
plain_file() {
	[ -f "$1" ] && [ ! -L "$1" ] && [ -s "$1" ]
}

# fetch_license downloads the license at URL to DEST, and fails when it cannot or
# what arrived is not a non-empty file.
fetch_license() {
	rm -f "$2" &&
		curl -fsSL --http1.1 \
			--connect-timeout 20 --max-time 120 \
			--retry 5 --retry-delay 5 --retry-all-errors \
			-o "$2" "$1" && plain_file "$2" && chmod 0644 "$2"
}

# notice_entry appends to NOTICES the entry for one tool: its name and version, its
# license, and where the license's text is in the image.
notice_entry() {
	printf '%s\n  License: %s\n  Text: %s\n\n' "$2" "$3" "$4" >>"$1"
}

# install_image_notices completes the notices of the tools the template installs
# outside apt under a license that asks for its text with every copy (#584), and
# writes /opt/billet/IMAGE_NOTICES, which names each one and where its license is.
# A package installed with apt carries its own under /usr/share/doc.
#
# THE TWO GITHUB TOOLS ARRIVE WITHOUT THEIR LICENSES: the Copilot CLI's tarball
# holds only the binary, and the firewall's release asset only the bundle. Each
# license is fetched from the tag of the version installed, read back from the
# directory the template's installer made, and lands beside the tool. Miniconda's
# installer and Packer's zip place their own, and one missing fails the build.
#
# THE BUILD TRUSTS THE ROOT IT BUILT, as every step after the template does (#614):
# it writes into it as root on this machine, and a tool the template reached
# through a symlinked directory is found by the gate, which resolves paths inside
# the image, rather than here.
install_image_notices() {
	local rootfs=$1 dir path version
	local tools="$rootfs$TOOLCACHE_DIR" notices="$rootfs/opt/billet/IMAGE_NOTICES"
	install -d -m 0755 "$rootfs/opt/billet"
	cat >"$notices" <<'NOTICES'
Notices for the billet guest image

This image is based on Ubuntu 24.04. billet builds it by running GitHub's actions/runner-images template on that base; neither Canonical nor GitHub publishes it.

Every package installed with apt carries its copyright and license in /usr/share/doc/<package>/copyright, and /opt/billet/IMAGE_SOURCES.tsv lists each one with its source package and version, where apt could fetch that version when the image was built, and whether its copyright names a GNU license. billet's own third-party notices are in /opt/billet/THIRD_PARTY_NOTICES, and the container hook's in /usr/local/lib/billet/container-hook/.

These tools are installed outside apt, under licenses that ask for their text with every copy:

NOTICES

	for dir in "$tools"/copilot-cli/*/*/; do
		[ -e "${dir}bin/copilot" ] || [ -L "${dir}bin/copilot" ] || continue
		version=${dir#"$tools/copilot-cli/"}
		version=${version%%/*}
		if ! [[ $version =~ $NOTICE_VERSION ]]; then
			echo "the toolcache holds the GitHub Copilot CLI as $version, which this build will not put in a URL" >&2
			exit 1
		fi
		if ! fetch_license "https://raw.githubusercontent.com/github/copilot-cli/v$version/LICENSE.md" "${dir}LICENSE.md"; then
			echo "could not fetch the license of the GitHub Copilot CLI $version, which must travel with it" >&2
			exit 1
		fi
		notice_entry "$notices" "GitHub Copilot CLI $version" "GitHub Copilot CLI License" "${dir#"$rootfs"}LICENSE.md"
	done

	for path in "$tools"/agentic-workflow-firewall-js/*/*/awf-bundle.js; do
		[ -e "$path" ] || [ -L "$path" ] || continue
		dir=${path%/awf-bundle.js}
		version=${dir#"$tools/agentic-workflow-firewall-js/"}
		version=${version%%/*}
		if ! [[ $version =~ $NOTICE_VERSION ]]; then
			echo "the toolcache holds the agentic workflow firewall as $version, which this build will not put in a URL" >&2
			exit 1
		fi
		if ! fetch_license "https://raw.githubusercontent.com/github/gh-aw-firewall/v$version/LICENSE" "$dir/LICENSE"; then
			echo "could not fetch the license of the agentic workflow firewall $version, which must travel with it" >&2
			exit 1
		fi
		notice_entry "$notices" "Agentic workflow firewall bundle $version" "MIT" "${dir#"$rootfs"}/LICENSE"
	done

	if [ -e "$rootfs/usr/share/miniconda" ] || [ -L "$rootfs/usr/share/miniconda" ]; then
		if ! plain_file "$rootfs/usr/share/miniconda/LICENSE.txt"; then
			echo "Miniconda is installed without the end user license agreement its installer places" >&2
			exit 1
		fi
		notice_entry "$notices" "Miniconda" "Miniconda End User License Agreement" /usr/share/miniconda/LICENSE.txt
	fi

	if [ -e "$rootfs/usr/local/bin/packer" ] || [ -L "$rootfs/usr/local/bin/packer" ]; then
		if ! plain_file "$rootfs/usr/local/bin/LICENSE.txt"; then
			echo "Packer is installed without the license its zip places beside it" >&2
			exit 1
		fi
		notice_entry "$notices" "Packer" "Business Source License 1.1" /usr/local/bin/LICENSE.txt
	fi

	cat >>"$notices" <<'NOTICES'
Two settings a deployment should know about:

ACCEPT_EULA=Y is set for every job, as on GitHub's hosted runners, so a package that asks for its license to be accepted when it is installed, such as Microsoft's SQL Server tools, is accepted on the job's behalf.

Anaconda's terms of service govern its own package repository, the defaults channel conda uses unless it is told otherwise. Read them before an organisation uses it.
NOTICES
	chmod 0644 "$notices"
}

# install_guest_billet builds billet from this tree into the image, with the newest
# go the image's toolcache carries, and installs Bazel's credential helper beside
# it. The go command's own GOTOOLCHAIN rule fetches (and verifies) a newer
# toolchain when go.mod asks for one the toolcache lacks.
install_guest_billet() {
	local rootfs=$1
	local candidate go="" newest=""
	for candidate in "$rootfs$TOOLCACHE_DIR"/go/*/"$TOOLCACHE_ARCH"/bin/go; do
		[ -x "$candidate" ] || continue
		local version=${candidate#"$rootfs$TOOLCACHE_DIR"/go/}
		version=${version%%/*}
		if [ -z "$newest" ] || [ "$(printf '%s\n%s\n' "$newest" "$version" | sort -V | tail -n 1)" = "$version" ]; then
			newest=$version
			go=$candidate
		fi
	done
	if [ -z "$go" ]; then
		echo "the image's toolcache carries no go to build billet with; the go and bazel" >&2
		echo "  build caches need billet inside the guest" >&2
		exit 1
	fi
	# UNDER /usr/libexec, ROOT'S ALONE, because root runs it: the agent, the terminal
	# and the browser engine. GitHub's template makes /opt writable by every account
	# (`chmod -R 777 /opt`, configure-system.sh), so a binary reached through /opt
	# could be swapped by any job for the next thing root runs. /opt/billet/bin keeps
	# links to it, for a job's PATH and for the container hook's mount, which
	# follows a link to what it names.
	install -d -m 0755 "$rootfs/usr/libexec/billet" "$rootfs/opt/billet/bin"
	CGO_ENABLED=0 GOOS=linux GOARCH="$GUEST_GOARCH" GOFLAGS=-mod=readonly \
		GOPATH="$WORK/go" GOCACHE="$WORK/go-build" \
		"$go" -C "$SCRIPT_DIR/.." build -trimpath -o "$rootfs/usr/libexec/billet/billet" ./cmd/billet
	chmod 0755 "$rootfs/usr/libexec/billet/billet"
	# The image redistributes billet, so it carries billet's notices too: the
	# binary embeds them (`billet version --notices`) and this is the same file.
	install -m 0644 "$SCRIPT_DIR/../internal/notices/THIRD_PARTY_NOTICES" \
		"$rootfs/opt/billet/THIRD_PARTY_NOTICES"
	install -m 0755 /dev/stdin "$rootfs/usr/libexec/billet/bazel-credential-helper" <<'HELPER'
#!/bin/sh
exec /usr/libexec/billet/billet cache credential-helper "$@"
HELPER
	ln -sfn /usr/libexec/billet/billet "$rootfs/opt/billet/bin/billet"
	ln -sfn /usr/libexec/billet/bazel-credential-helper "$rootfs/opt/billet/bin/bazel-credential-helper"
	install_cache_sudoers "$rootfs"
	echo "guest billet: built with go $newest"
}

# install_cache_sudoers keeps the node's endpoint and bearer, and the trust of
# its authority, across sudo in the image at $1, and ends the build unless sudo's
# whole policy parses and reads the drop-in: one it parses but never includes
# keeps nothing.
#
# GIT UNDER sudo GOES THROUGH THE NODE TOO. sudo resets the environment, so
# root's git, which the image's gitconfig also sends to the node, had no session
# for the credential helper to give and failed a fetch GitHub would have
# answered. The drop-in names the variables, never their values, which stay in
# the runner's environment (measured on ubuntu:24.04, sudo 1.9.15p5, 2026-10-22:
# without it neither crossed; with it both crossed sudo, sudo -i, sudo -u root
# and sudo sh -c, though not su -, which starts a login of its own).
#
# AND SO DOES npm, WHOSE REGISTRY IS REMAPPED FOR EVERY PROCESS IN THE GUEST
# (ADR-020). The Node a guest carries did not take the node's authority from the
# system store it also joins, so a root npm met the node's certificate without
# the bundle and refused it; the four variables that name the bundle cross with
# the bearer (measured in a guest on ubuntu-01, 2026-10-23, Node 22, against a
# stand-in authority on the npm remap's own address: sudo node and sudo -i node
# were refused UNABLE_TO_VERIFY_LEAF_SIGNATURE without them, and sudo node,
# sudo -i node, sudo sh -c and sudo curl all completed with them). The Actions
# cache's remap of the results host is the same case, and a root Node refused the
# node's own certificate there too until this drop-in (measured the same day).
#
# ONLY AT BILLET'S OWN BUNDLE, the agent's and the copy the job-started hook
# publishes, so a job that points one of them at a CA of its own leaves root's
# tools on their own roots as before. The match is on the path, not the file: a
# step that deletes the hook's copy from RUNNER_TEMP breaks root's tools as it
# already breaks its own, which name the same path. sudo keeps
# a NAME=value entry only for that exact value (measured on ubuntu:24.04, sudo
# 1.9.15p5, 2026-10-23: both bundle paths crossed sudo and sudo -i, and a job's
# own path and a longer one did not).
#
# BILLET_SHARED_SUDOERS_BEGIN
install_cache_sudoers() {
	local rootfs=$1 parsed name keep=""
	local runner_home=${BILLET_RUNNER_HOME:-/home/runner/runner}
	local agent_bundle=$runner_home/_work/_billet/actions-cache-ca.pem
	local hook_bundle=$runner_home/_work/_temp/billet-actions-cache-ca.pem
	for name in NODE_EXTRA_CA_CERTS SSL_CERT_FILE REQUESTS_CA_BUNDLE CURL_CA_BUNDLE; do
		keep+=" $name=$agent_bundle $name=$hook_bundle"
	done
	printf 'Defaults env_keep += "%s"\nDefaults env_keep += "%s"\n' \
		"BILLET_CACHE_ENDPOINT BILLET_CACHE_TOKEN" "${keep# }" |
		install -m 0440 /dev/stdin "$rootfs/etc/sudoers.d/billet-cache"
	if ! parsed=$(chroot "$rootfs" visudo -c 2>&1); then
		printf '%s\n' "$parsed" >&2
		echo "the image's sudoers policy does not parse with the build caches' drop-in" >&2
		exit 1
	fi
	case "$parsed" in
	*"/etc/sudoers.d/billet-cache: parsed OK"*) ;;
	*)
		printf '%s\n' "$parsed" >&2
		echo "the image's sudoers policy does not read /etc/sudoers.d/billet-cache" >&2
		exit 1
		;;
	esac
}
# BILLET_SHARED_SUDOERS_END

# THE COMPONENTS THE PUBLISHED IMAGE LEAVES OUT (#584), whose licenses forbid
# billet redistributing them; differences.tsv skips their installers. The one
# list is check-guest-component.sh's, which a test holds to config.ImageComponents,
# narrowed to what this machine's template installs: GitHub's arm64 template
# installs Firefox alone of the five (ADR-022), so that is all the arm64 guest
# leaves out. Set in main, once need_tools has said whether jq is there to ask with.
COMPONENTS=""

# install_completer puts the image's completer at /opt/billet/complete: what a
# deployment that accepts a component runs, chrooted into the image, to install
# it before the image is imported (completion contract 1). The AMI build installs
# the same one on its builder (ADR-022), so it is one script both run.
install_completer() {
	"$SCRIPT_DIR/runner-images/install-completer.sh" "$1" "$TOOLSET_FILE"
	echo "completer: installed for $COMPONENTS"
}

# components_record prints the components record of a generation published
# straight from this build: everything it leaves out, sorted, and nothing
# installed, in the JSON ceph.SetComponents writes.
components_record() {
	# shellcheck disable=SC2086 # the names are words, split on purpose
	jq -cn '{left_out: ($ARGS.positional | sort), installed: {}}' --args $COMPONENTS
}

# TRIAL_TIMEOUT bounds one component's trial completion; the Android SDK is
# several gigabytes, and GitHub's own tests run after each.
TRIAL_TIMEOUT="${TRIAL_TIMEOUT:-90m}"

# TRIAL_POLL is how often a trial samples the builder's disk while it runs, in
# seconds: often, because an archive downloaded, unpacked and deleted between two
# samples is space the completion needed and the measurement missed. The quarter
# added to the peak is for what sampling misses and the vendor's next release adds.
TRIAL_POLL="${TRIAL_POLL:-1}"

# TRIAL_REPORT is where the completer reports: under /run, which is bound into the
# copy, so the builder reads what the completer wrote inside it. TRIAL_PATH is the
# PATH it runs the completer with, and nothing else of the build's environment.
TRIAL_REPORT="${TRIAL_REPORT:-/run/billet-completion-trial.report}"
TRIAL_PATH="${TRIAL_PATH:-/usr/sbin:/usr/bin:/sbin:/bin}"

# fs_used prints the bytes in use on the filesystem holding DIR.
fs_used() {
	local used
	used=$(df -B1 --output=used "$1" | tail -n 1 | tr -dc '0-9')
	[ -n "$used" ] || return 1
	printf '%s\n' "$used"
}

# trial_completion completes a copy of IMG with each component, one at a time, the
# way a deployment's completion microVM does (completion contract 1), and refuses
# the build unless every component installs, passes GitHub's tests for it and
# check-guest-component.sh's, and leaves the image carrying what it should. It
# writes $WORK/components.json, the components with the space each needed, which
# write-image-manifest.sh declares.
#
# A COPY, NEVER THE IMAGE: IMG is mounted read-only beneath an overlay whose upper
# layer is on the builder's disk, so the published image carries none of what a
# trial installed, and every component starts from the image as published.
#
# THE SPACE IS MEASURED, NEVER GUESSED. The builder's disk is sampled while the
# completer runs, and the most it grew by, with a quarter more for what the
# vendor's next release adds, is what a node grows the image by before
# completing it. Nothing else writes to that disk while a trial runs.
#
# THE COMPLETER'S EXIT STATUS DECIDES NOTHING, as the contract says; its report
# and the checks after it do.
trial_completion() {
	local img=$1 dir="$WORK/trial" report="$TRIAL_REPORT" sub
	local component before peak used line status space components="[]" trial_env

	TRIAL_DIR=$dir
	mkdir -p "$dir/lower"
	mount -o loop,ro,noload "$img" "$dir/lower"

	for component in $COMPONENTS; do
		echo "trial completion: $component"
		# NOTHING IS MOUNTED HERE: the copy before was unmounted, and proved so.
		rm -rf "$dir/upper" "$dir/work"
		mkdir -p "$dir/upper" "$dir/work" "$dir/merged"
		# metacopy=on, OR THE MEASUREMENT IS OF THE OVERLAY: the completer's last act
		# is configure-system.sh's chmod -R of /opt and /usr/share, which without it
		# copies every file of the toolcache up into the upper layer, and the first
		# trials measured 24 GiB of that for Firefox (2026-10-20). On a node the
		# completer changes the image's own inodes, which costs no space.
		mount -t overlay overlay \
			-o "lowerdir=$dir/lower,upperdir=$dir/upper,workdir=$dir/work,metacopy=on" "$dir/merged"
		for sub in proc sys dev dev/pts run; do
			mount --bind "/$sub" "$dir/merged/$sub"
		done
		# THE CREDENTIAL, AND ONLY IT, where the completer is told it is: it lives
		# beside the token, on a mount nothing else bound here reaches, and is seen at
		# a fixed path of the copy's own.
		if [ -n "$GITHUB_CREDENTIALS" ]; then
			mkdir -p "$dir/merged$TRIAL_GITHUB_DIR"
			mount --bind "$GITHUB_CREDENTIALS" "$dir/merged$TRIAL_GITHUB_DIR"
		fi
		rm -f "$report"

		# THE INSTALLERS ASK GITHUB'S API TOO (geckodriver, CodeQL's bundle), on this
		# builder's address: through the token's configuration, which the copy has
		# bound in, never through a file in the copy.
		trial_env=(PATH="$TRIAL_PATH" BILLET_COMPLETION_REPORT="$report")
		[ -z "$GITHUB_CREDENTIALS" ] || trial_env+=(CURL_HOME="$TRIAL_GITHUB_DIR")

		before=$(fs_used "$dir")
		peak=$before
		env -i "${trial_env[@]}" \
			timeout -k 60 "$TRIAL_TIMEOUT" chroot "$dir/merged" /opt/billet/complete/run "$component" &
		TRIAL_PID=$!
		while kill -0 "$TRIAL_PID" 2>/dev/null; do
			used=$(fs_used "$dir")
			[ "$used" -le "$peak" ] || peak=$used
			sleep "$TRIAL_POLL"
		done
		wait "$TRIAL_PID" || true
		TRIAL_PID=""
		used=$(fs_used "$dir")
		[ "$used" -le "$peak" ] || peak=$used

		status=0
		line=$(grep -xE "installed=$component [0-9A-Za-z][0-9A-Za-z.+:~_-]{0,63}" "$report") || status=$?
		case "$status" in
		0) ;;
		1)
			echo "the trial completion did not install $component; its report says:" >&2
			cat "$report" >&2 || true
			exit 1
			;;
		*)
			echo "could not read the trial completion's report for $component (grep $status)" >&2
			exit 1
			;;
		esac

		if ! "$SCRIPT_DIR/check-guest-component.sh" present "$component" "$dir/merged"; then
			echo "a copy completed with $component does not carry what it should" >&2
			exit 1
		fi

		unmount_under "$dir/merged"
		space=$(((peak - before) * 5 / 4))
		space=$(((space + 1048575) / 1048576 * 1048576))
		[ "$space" -ge 67108864 ] || space=67108864
		components=$(jq -c --arg name "$component" --argjson space "$space" \
			'. + [{name: $name, space: $space}]' <<<"$components")
		echo "trial completion: ${line#installed=}, needing $space bytes"
	done

	unmount_under "$dir"
	TRIAL_DIR=""
	rm -rf "$dir"

	# READABLE BY THE WORKFLOW'S OWN USER, which writes the manifest from it after
	# this, run as root, returns, whatever umask the build inherited.
	printf '%s\n' "$components" >"$WORK/components.json.tmp"
	chmod 0644 "$WORK/components.json.tmp"
	mv "$WORK/components.json.tmp" "$WORK/components.json"
}

read_guest_contract() {
	local rootfs="$1"
	local agent="$rootfs/usr/local/bin/billet-agent"

	if [ ! -r "$agent" ]; then
		echo "no agent at $agent to read a guest contract from. If the image was already" >&2
		echo "unmounted, this ran too late: everything describing the image reads files" >&2
		echo "inside it and must happen before unmount_rootfs." >&2
		return 1
	fi

	local contract
	contract=$(sed -n 's/^WANT_CONTRACT=\([0-9][0-9]*\)$/\1/p' "$agent" | head -1)

	if [ -z "$contract" ]; then
		echo "could not read the guest contract out of the agent that was just installed;" >&2
		echo "refusing to describe an image whose protocol version is unknown" >&2
		return 1
	fi

	printf '%s\n' "$contract"
}

# verify_toolset proves the vendored declaration is the file that was pinned.
#
# CHECKED HERE TOO, NOT ONLY IN GO. internal/runnerimages verifies it on the path
# that reads it, and this script reads the same file through jq -- so a check that
# lived only on the Go side would leave the thing that actually BUILDS THE IMAGE
# trusting whatever is on disk. This file decides what goes into an image that
# runs other people's CI, so an edit to it without an edit to the pin has to stop
# the build rather than quietly change every image made afterwards.
verify_toolset() {
	[ -r "$TOOLSET_FILE" ] || {
		echo "cannot read the vendored toolset at $TOOLSET_FILE; run this from a checkout" >&2
		exit 1
	}

	[ -r "$TOOLSET_PIN" ] || {
		echo "cannot read $TOOLSET_PIN, which names the digest the toolset must have" >&2
		exit 1
	}

	# THE FIRST LINE IS x64's, `<commit> <sha256>`; each after it `<arch> <sha256>`.
	local want got
	if [ "$TOOLSET_PIN_KEY" = x64 ]; then
		want=$(awk 'NR==1{print $2}' "$TOOLSET_PIN")
	else
		want=$(awk -v k="$TOOLSET_PIN_KEY" 'NR>1 && $1==k{print $2; exit}' "$TOOLSET_PIN")
	fi
	got=$(sha256sum "$TOOLSET_FILE" | cut -d' ' -f1)

	if [ "$want" != "$got" ]; then
		echo "the vendored toolset hashes to $got and pinned.txt names $want." >&2
		echo "Refresh both together, or restore the file. This declares what every image" >&2
		echo "built from here contains, so an unreviewed edit is an unreviewed image." >&2
		exit 1
	fi
}

# MOUNTED_ROOTFS is the mountpoint this build is currently writing through, or
# empty. The trap reads it, so it must be set BEFORE the mount and cleared AFTER
# the unmount rather than around them.
MOUNTED_ROOTFS=""

# unmount_rootfs is the trap, and it is installed before anything is mounted.
#
# A LEFTOVER MOUNT IS NOT A COSMETIC PROBLEM HERE. The build writes THROUGH the
# mountpoint, and the next run's first act is `rm -rf "$WORK"` -- so a build that
# died between mount and unmount leaves the next one recursively deleting the
# CONTENTS OF A LIVE FILESYSTEM rather than the directory it thinks it is
# clearing. That is the workspace guard being satisfied by exactly the state it
# cannot protect against.
unmount_rootfs() {
	[ -n "$MOUNTED_ROOTFS" ] || return 0

	# NOT WHILE A MACHINE MAY STILL HOLD IT. A booted image that could not be proved
	# stopped keeps its mount: unmounting would detach the filesystem under it and
	# leave it writing to an image the next run deletes through. The next run
	# stops the machine before it clears the workspace.
	if [ -n "$RUNNER_IMAGES_STUCK" ]; then
		echo "leaving $MOUNTED_ROOTFS mounted: the machine booted on it could not be proved stopped" >&2
		return 0
	fi

	# SYNCED FIRST. The image file is what gets packed and published, and an
	# unmount that reports success after a lazy detach can leave data unwritten.
	sync

	if mountpoint -q "$MOUNTED_ROOTFS" 2>/dev/null; then
		umount "$MOUNTED_ROOTFS" || umount -l "$MOUNTED_ROOTFS" || true
	fi

	MOUNTED_ROOTFS=""
}

# THE SIGNAL TRAPS RE-RAISE; THE EXIT TRAP DOES NOT.
#
# A bash signal trap does NOT terminate the shell. Installing unmount_rootfs
# directly on INT and TERM meant a signal arriving while the build waited on a
# child would unmount the filesystem, clear MOUNTED_ROOTFS, and then RESUME the
# build -- writing every subsequent step onto the host directory the image used
# to cover, and packing an image that stops at whatever was installed when the
# signal landed. Cleaning up, restoring the default handler and re-raising is
# what makes the shell actually die from the signal it was sent.
on_signal() {
	local signal="$1"

	forget_github_credentials || true
	stop_runner_images
	unmount_trial
	unmount_rootfs

	trap - "$signal"
	kill -s "$signal" $$
}

# GITHUB_CREDENTIALS is the directory holding the GitHub API token and the curl
# configuration that sends it to api.github.com alone, or empty; the traps read it.
GITHUB_CREDENTIALS=""
# Where a trial completion's copy sees that directory: a fixed path of the copy's
# own, outside anything the completer cleans and whatever the token's own path is.
TRIAL_GITHUB_DIR=/var/lib/billet-github-api

# prepare_github_credentials copies the token into GITHUB_CREDENTIALS, a fresh
# directory beside the token file, on the tmpfs its giver keeps it on, proved one:
# so whoever made that tmpfs ends every copy by unmounting it (the workflow does,
# whatever the build did), and nothing else a chroot of the image is given holds
# one. The runner copies it into the booted image's own /run for the template, and
# the trial completion binds this directory alone into its copy. No token is a
# build that asks GitHub's API anonymously, and says so.
prepare_github_credentials() {
	if [ -z "$GITHUB_API_TOKEN_FILE" ]; then
		echo "no BILLET_GITHUB_API_TOKEN_FILE: the template and the trial completion ask GitHub's API anonymously, 60 times an hour per address"
		return 0
	fi
	if [ ! -r "$GITHUB_API_TOKEN_FILE" ]; then
		echo "BILLET_GITHUB_API_TOKEN_FILE names $GITHUB_API_TOKEN_FILE, which cannot be read" >&2
		return 1
	fi
	# THE FILE ITSELF, never a link: the tmpfs proved below is its directory's.
	if [ -L "$GITHUB_API_TOKEN_FILE" ]; then
		echo "BILLET_GITHUB_API_TOKEN_FILE names $GITHUB_API_TOKEN_FILE, which is a symbolic link" >&2
		return 1
	fi
	# A REGULAR FILE OF A TOKEN'S SIZE, before anything copies it: a FIFO would hold
	# the build, and a device or a large file would fill the tmpfs it is copied to.
	local size
	if [ ! -f "$GITHUB_API_TOKEN_FILE" ] || ! size=$(wc -c <"$GITHUB_API_TOKEN_FILE") ||
		[ "$size" -gt 4097 ]; then
		echo "BILLET_GITHUB_API_TOKEN_FILE names $GITHUB_API_TOKEN_FILE, which is not a regular file of a token's size" >&2
		return 1
	fi
	local parent fs
	# THE DIRECTORY AS IT IS, NOT AS IT IS SPELLED: a link to it, inside WORK say,
	# goes when WORK is cleared, and the copy made through it would be left behind.
	if ! parent=$(dirname -- "$GITHUB_API_TOKEN_FILE") || [ -z "$parent" ] ||
		! parent=$(realpath -- "$parent") || [ -z "$parent" ]; then
		echo "could not tell which directory holds $GITHUB_API_TOKEN_FILE" >&2
		return 1
	fi
	if ! fs=$(stat -f -c %T -- "$parent"); then
		echo "could not tell what filesystem $parent is on, so the GitHub API token is not copied there" >&2
		return 1
	fi
	if [ "$fs" != tmpfs ]; then
		echo "$parent, which holds the GitHub API token, is on ${fs:-an unnamed filesystem}, not a tmpfs; refusing to write copies of it to a disk" >&2
		return 1
	fi
	GITHUB_CREDENTIALS=$(mktemp -d "$parent/build.XXXXXX") || return 1
	# COPIED, NEVER READ INTO THE SHELL (an expansion is what xtrace prints), and no
	# more than a token's size of it whatever the file became since it was measured.
	(umask 077 && head -c 4098 -- "$GITHUB_API_TOKEN_FILE" >"$GITHUB_CREDENTIALS/token" &&
		chmod 0600 "$GITHUB_CREDENTIALS/token") || return 1
	# WRITTEN FOR WHERE THE TRIAL'S COPY SEES IT; the runner writes the template's own.
	"$SCRIPT_DIR/github-api-credentials.sh" "$GITHUB_CREDENTIALS/token" "$GITHUB_CREDENTIALS" "$TRIAL_GITHUB_DIR"
}

# credentials_outside_work fails when the token's copy, and so the token it was
# copied beside, is at or under WORK, which the build unmounts and deletes as it
# starts, the caller's token with it.
credentials_outside_work() {
	[ -n "$GITHUB_CREDENTIALS" ] || return 0
	local credentials
	if ! credentials=$(realpath -- "$GITHUB_CREDENTIALS"); then
		echo "could not tell where the GitHub API token's copy is" >&2
		return 1
	fi
	case "$credentials/" in
		"$WORK"/*)
			echo "BILLET_GITHUB_API_TOKEN_FILE is under WORK=$WORK, which this build clears; keep it on a tmpfs of its own" >&2
			return 1
			;;
	esac
}

# forget_github_credentials removes the token and its configuration once nothing
# left asks GitHub's API, and from the traps.
forget_github_credentials() {
	[ -n "$GITHUB_CREDENTIALS" ] || return 0
	if ! rm -rf -- "$GITHUB_CREDENTIALS"; then
		echo "could not remove the GitHub API credential at $GITHUB_CREDENTIALS" >&2
		return 1
	fi
	GITHUB_CREDENTIALS=""
}

# TRIAL_DIR is the directory a trial completion has mounts under, or empty, and
# TRIAL_PID the completer it is running; the traps read both.
TRIAL_DIR=""
TRIAL_PID=""

# unmount_trial stops a trial completion's completer and takes down every mount
# under TRIAL_DIR, deepest first: the image mounted read-only, the overlay a copy
# is completed in, and the builder's /proc, /sys, /dev and /run bound into it.
# BOUND FROM THE BUILDER, which is why a trial's mounts must never outlive it: the
# next build's first act is a recursive delete of the workspace.
unmount_trial() {
	[ -n "$TRIAL_DIR" ] || return 0

	if [ -n "$TRIAL_PID" ]; then
		kill "$TRIAL_PID" 2>/dev/null || true
		wait "$TRIAL_PID" 2>/dev/null || true
		TRIAL_PID=""
	fi

	unmount_under "$TRIAL_DIR"
	TRIAL_DIR=""
}

# unmount_under unmounts every mount at or under DIR, deepest first, lazily when a
# plain unmount refuses, and fails when any is still there afterwards.
#
# THE MOUNT TABLE IS READ BEFORE IT IS FILTERED, both times: a findmnt that could
# not answer is not a workspace with nothing mounted in it.
unmount_under() {
	local dir=${1%/} table target under
	if ! table=$(findmnt -rn -o TARGET); then
		echo "could not read the mount table to unmount what is under $dir" >&2
		return 1
	fi
	under=$(awk -v dir="$dir" '$0 == dir || index($0, dir "/") == 1' <<<"$table" | sort -r)
	while IFS= read -r target; do
		[ -n "$target" ] || continue
		umount "$target" 2>/dev/null || umount -l "$target" || true
	done <<<"$under"

	if ! table=$(findmnt -rn -o TARGET); then
		echo "could not read the mount table to prove nothing is mounted under $dir" >&2
		return 1
	fi
	if [ -n "$(awk -v dir="$dir" '$0 == dir || index($0, dir "/") == 1' <<<"$table")" ]; then
		echo "something is still mounted under $dir" >&2
		return 1
	fi
}

# THE ORDER IS IN THE TRAP, NOT INSIDE EITHER FUNCTION. The machine booted on the
# rootfs is stopped before the rootfs is unmounted, and unmount_rootfs refuses when
# that stop could not be proved; the sequence is stated once, here. A trial
# completion mounts the finished image, never the rootfs, after both.
# THE TOKEN GOES FIRST: errexit holds in a trap, so a stop or an unmount that fails
# ends it, and whatever came after would be left behind.
trap 'forget_github_credentials || true; stop_runner_images; unmount_trial; unmount_rootfs' EXIT
trap 'on_signal INT' INT
trap 'on_signal TERM' TERM

# clear_stale_mount refuses to delete a workspace with a live mount inside it.
#
# UNMOUNTED, NOT DELETED THROUGH. If an earlier run left the filesystem mounted,
# unmount it here; if that cannot be done, stop rather than continue -- because
# the next statement is a recursive delete and the operator can fix a mount they
# are told about.
clear_stale_mount() {
	local dir="$1"

	mountpoint -q "$dir" 2>/dev/null || return 0

	echo "an earlier build left $dir mounted; unmounting it before clearing the workspace" >&2

	if ! umount "$dir" && ! umount -l "$dir"; then
		echo "could not unmount $dir. Refusing to continue: the next step deletes this" >&2
		echo "directory recursively, and doing that through a live mount would erase the" >&2
		echo "filesystem it points at rather than the workspace." >&2
		exit 1
	fi
}

# RUNNER_IMAGES_BOOTED is the root filesystem booted under systemd-nspawn, or
# empty. POWERED OFF BEFORE ANY UNMOUNT, because a booted machine holds the
# filesystem and every mount inside it. RUNNER_IMAGES_STUCK is set when a stop
# could not be proved, and keeps the filesystem mounted from then on.
RUNNER_IMAGES_BOOTED=""
RUNNER_IMAGES_STUCK=""

# stop_runner_images powers off the booted image, if there is one, and says
# whether it could prove it did.
stop_runner_images() {
	[ -n "$RUNNER_IMAGES_BOOTED" ] || return 0

	if ! BILLET_RI_ROOTFS="$RUNNER_IMAGES_BOOTED" "$SCRIPT_DIR/runner-images-nspawn.sh" stop; then
		RUNNER_IMAGES_STUCK=1
		echo "the machine booted on $RUNNER_IMAGES_BOOTED could not be proved stopped" >&2
		return 1
	fi
	RUNNER_IMAGES_BOOTED=""
}

# runner_images_machine names this workspace's machine, so builds in two
# workspaces on one host never share (or stop) one. Twelve characters, so the
# machine's link is exactly ve-<name> (see runner-images-nspawn.sh).
runner_images_machine() {
	local digest
	# CHECKED ON ITS OWN, not inside printf's argument, whose status would hide a
	# failed hash and name the machine "bri-".
	digest=$(printf '%s' "$WORK" | sha256sum) || return 1
	digest=${digest:0:8}
	if ! [[ $digest =~ ^[0-9a-f]{8}$ ]]; then
		echo "could not derive this workspace's machine name from its digest" >&2
		return 1
	fi
	printf 'bri-%s\n' "$digest"
}

# recover_runner_images stops every machine that may still hold this workspace's
# filesystem: each registered machine whose root is this rootfs, through the unit
# systemd says holds it, and this workspace's own machine, whose forwarding rules
# only its own name removes. It fails when the machines cannot be listed, a
# property cannot be read, or any of them cannot be proved stopped, because the
# caller clears the workspace next. There is no record to trust: a machine is
# found by what it holds, not by what a file says its name was.
recover_runner_images() {
	local rootfs="$1" driver="$SCRIPT_DIR/runner-images-nspawn.sh" listed rest line name root unit own
	# NO machinectl, NO MACHINE, but only while systemd-nspawn is absent too: they
	# ship in one package, and nspawn without machinectl cannot be asked.
	if ! command -v machinectl >/dev/null 2>&1; then
		if command -v systemd-nspawn >/dev/null 2>&1; then
			echo "systemd-nspawn is installed and machinectl is not, so this host's machines cannot be listed" >&2
			return 1
		fi
		return 0
	fi
	if ! listed=$(machinectl list --no-legend --no-pager 2>&1); then
		echo "could not list this host's machines: $listed" >&2
		return 1
	fi
	# SPLIT IN THE SHELL, line by line from the captured listing, with no parser
	# or read that could fail into a shorter list.
	rest=$listed$'\n'
	while [ -n "$rest" ]; do
		line=${rest%%$'\n'*}
		rest=${rest#*$'\n'}
		line=${line#"${line%%[![:space:]]*}"}
		name=${line%%[[:space:]]*}
		[ -n "$name" ] || continue
		# A MACHINE GONE BEFORE ITS ROOT IS READ may have left its processes in a
		# unit this never learned, so it is not known to be stopped; and an empty
		# root is no evidence that it is elsewhere. machinectl's own diagnostic
		# goes to stderr, never into the value compared.
		if ! root=$(machinectl show --property=RootDirectory --value "$name") || [ -z "$root" ]; then
			echo "could not read machine $name's root" >&2
			return 1
		fi
		[ "$root" = "$rootfs" ] || continue
		if ! unit=$(machinectl show --property=Unit --value "$name" 2>&1) || [ -z "$unit" ]; then
			echo "could not read the unit holding machine $name: $unit" >&2
			return 1
		fi
		BILLET_RI_MACHINE="$name" BILLET_RI_UNIT="$unit" BILLET_RI_ROOTFS="$rootfs" "$driver" stop ||
			return 1
	done
	own=$(runner_images_machine) || return 1
	BILLET_RI_MACHINE="$own" BILLET_RI_ROOTFS="$rootfs" "$driver" stop
}

# install_cloud_base unpacks Ubuntu's 24.04 cloud root filesystem, pinned in
# scripts/runner-images/base.pin, into the mounted image and makes it a billet
# guest's base: the filesystem GitHub's template starts from on Azure, without
# Azure.
#
# ONE LINE PER MACHINE, the file naming its architecture, each sum from the same
# signature-checked SHA256SUMS.
install_cloud_base() {
	local rootfs="$1" release="" file="" sum="" line
	line=$(awk -v a="$BASE_ARCH" '$2 ~ ("-" a "-root\\.tar\\.xz$") {print; exit}' \
		"$SCRIPT_DIR/runner-images/base.pin")
	if [ -n "$line" ]; then
		read -r release file sum <<<"$line"
	fi
	if [ -z "$sum" ]; then
		echo "scripts/runner-images/base.pin names no release, file and sha256 for $BASE_ARCH" >&2
		exit 1
	fi

	local tarball="$WORK/$file"
	curl -fsSL --http1.1 \
		--connect-timeout 20 --max-time 900 \
		--retry 5 --retry-delay 5 --retry-all-errors \
		-o "$tarball" \
		"https://cloud-images.ubuntu.com/releases/noble/$release/$file"

	# VERIFIED BEFORE IT IS UNPACKED, against the sum pinned from a SHA256SUMS
	# whose signature was checked when the pin was written.
	echo "$sum  $tarball" | sha256sum -c -

	tar --numeric-owner --xattrs --xattrs-include='*' -xJpf "$tarball" -C "$rootfs"
	rm -f "$tarball"

	# THE CLOUD IMAGE MOUNTS / BY LABEL, and this filesystem has none: the kernel
	# mounts the root from its command line.
	printf '# the root filesystem is mounted by the kernel from its command line\n' \
		>"$rootfs/etc/fstab"

	# NO CLOUD-INIT: a guest takes its registration from billet's metadata agent,
	# and cloud-init would wait at every boot for a datasource that is not there.
	touch "$rootfs/etc/cloud/cloud-init.disabled"

	write_apt_sources "$rootfs" "$APT_URIS"
	rm -f "$rootfs/etc/apt/sources.list"
	install -m 0644 /dev/stdin "$rootfs/etc/apt/apt.conf.d/90billet-fetch" <<'APTCONF'
Acquire::Retries "3";
Acquire::http::Timeout "30";
Acquire::https::Timeout "30";
APTCONF
}

# write_apt_sources writes the image's one deb822 source for $SUITE from URIS.
write_apt_sources() {
	local rootfs="$1" uris="$2"
	cat >"$rootfs/etc/apt/sources.list.d/ubuntu.sources" <<EOF
Types: deb
URIs: $uris
Suites: $SUITE $SUITE-updates $SUITE-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
EOF
}

# run_runner_images_build boots the base under systemd-nspawn, runs GitHub's
# template in it through scripts/run-runner-images.sh, and powers it off; then
# adds what the guest mechanism needs that GitHub's image has no reason to carry.
run_runner_images_build() {
	local rootfs="$1" driver="$SCRIPT_DIR/runner-images-nspawn.sh"

	# THE IMAGE'S OWN RESOLVER COMES BACK AFTER THE BOOT. nspawn replaces
	# /etc/resolv.conf with the builder's uplink servers for the build, and an image
	# shipping that file would resolve through the builder's DNS wherever it runs.
	cp -a "$rootfs/etc/resolv.conf" "$WORK/resolv.conf.image"

	RUNNER_IMAGES_BOOTED="$rootfs"
	BILLET_RI_ROOTFS="$rootfs" "$driver" start

	BILLET_RI_ROOTFS="$rootfs" \
		BILLET_RI_TARGET="$driver" \
		BILLET_RI_SCOPE="$SCOPE" \
		BILLET_RI_IMAGE_VERSION="$(date -u +%Y%m%d).billet" \
		BILLET_RI_OUT="$WORK/runner-images" \
		BILLET_RI_GITHUB_TOKEN_FILE="${GITHUB_CREDENTIALS:+$GITHUB_CREDENTIALS/token}" \
		"$SCRIPT_DIR/run-runner-images.sh"

	# WHAT THE GUEST MECHANISM NEEDS THAT GITHUB'S IMAGE DOES NOT CARRY: dnsmasq-base
	# for the cache's DNS remap, networkd, resolved and netplan for the network the
	# agent reaches the metadata service over, libicu74 for the .NET runner,
	# e2fsprogs because the host grows this filesystem, the two a hosted runner has
	# that CI jobs here installed every run, and tmux, which a workspace's coding agent
	# runs in so its owner can attach to it (#1151). apt skips any GitHub already put in.
	# IN THE BOOTED MACHINE, where the network is: a chroot has no resolver once
	# the image's own is back.
	#
	# THE SOURCE MANIFEST IS WRITTEN HERE, after the last package lands and while apt
	# still has the lists of every source the template left configured, which is
	# the only point where apt can say where each installed version came from
	# (#584): /opt/billet/IMAGE_SOURCES.tsv names every package, its source package
	# and version, where apt can fetch it, and whether it is under a GNU license.
	install -m 0644 "$SCRIPT_DIR/runner-images/source-manifest.py" "$rootfs/var/tmp/billet-source-manifest.py"
	BILLET_RI_ROOTFS="$rootfs" "$driver" exec /bin/bash -euxc '
		apt-get update -qq
		apt-get install -y --no-install-recommends "$@"
		install -d -m 0755 /opt/billet
		python3 /var/tmp/billet-source-manifest.py /opt/billet/IMAGE_SOURCES.tsv
		apt-get clean
		rm -rf /var/lib/apt/lists/*' bash \
		dnsmasq-base systemd-resolved netplan.io libicu74 e2fsprogs apparmor python3-apt tmux
	rm -f "$rootfs/var/tmp/billet-source-manifest.py"

	stop_runner_images

	rm -f "$rootfs/etc/resolv.conf"
	cp -a "$WORK/resolv.conf.image" "$rootfs/etc/resolv.conf"

	# ONE MACHINE ID PER GUEST: the boot above wrote one, and a clone that carried
	# it would share it with every other guest of this generation.
	: >"$rootfs/etc/machine-id"
}

# write_image_env writes /etc/billet-image-env, the environment the agent hands
# the job, from the NAME=VALUE lines GitHub's scripts wrote to /etc/environment:
# ImageOS, ImageVersion, the JAVA_HOME and GOROOT lines, ANDROID_HOME, the tool
# cache and GitHub's PATH, as a hosted runner exports them.
#
# THE AGENT PASSES EACH LINE AS IT IS, as the job's whole environment, so each
# line is made a plain NAME=VALUE here by pam-environment.awk, the reader the build's own steps
# use; and $HOME, which GitHub writes into PATH and XDG_CONFIG_HOME for a login
# shell to expand, is the runner's home, which nothing downstream expands.
#
# THROUGH write-image-env.sh, the one writer of it, which the image's completer
# runs again after it installs what the image left out (#584).
write_image_env() {
	local rootfs="$1"
	"$SCRIPT_DIR/runner-images/write-image-env.sh" "$rootfs/etc/environment" \
		"$rootfs/etc/billet-image-env"
}

need_root() {
	if [ "$(id -u)" -ne 0 ]; then
		echo "this builds a filesystem and maps a block device; run it as root" >&2
		exit 1
	fi
}

need_tools() {
	local missing=()
	# flock IS REQUIRED, NOT OPTIONAL. Without it two builds share a workspace,
	# and the first thing each does is unmount and recursively delete it.
	# mountpoint likewise: the stale-mount guard is what stops that delete from
	# running through a live filesystem, and a guard whose tool is missing is not
	# a guard.
	# systemd-nspawn, machinectl and systemd-run BOOT THE IMAGE the scripts run in;
	# curl, sha256sum and xz fetch and verify its base.
	local tools=(mkfs.ext4 e2fsck chroot jq flock mountpoint
		systemd-nspawn machinectl systemd-run curl sha256sum xz)
	for t in "${tools[@]}"; do
		command -v "$t" >/dev/null 2>&1 || missing+=("$t")
	done

	# rbd IS REQUIRED ONLY WHEN THIS PUBLISHES.
	#
	# PUBLISH=no builds the filesystem and stops, which is exactly what a CI runner
	# does -- it has no Ceph cluster to publish into and no reason to install a
	# client for one. Requiring it unconditionally made the hosted build fail after
	# the kernel had already been built, on a tool it was never going to use, with a
	# message telling the operator to install ceph-common on a machine that has no
	# cluster.
	if [ "$PUBLISH" = "yes" ]; then
		command -v rbd >/dev/null 2>&1 || missing+=("rbd")
	fi

	if [ ${#missing[@]} -ne 0 ]; then
		echo "missing: ${missing[*]} (apt-get install systemd-container xz-utils e2fsprogs ceph-common)" >&2
		exit 1
	fi

	# THE GUEST'S MACHINE IS THE HOST'S, and billet builds guests for two.
	if [ -z "$SCOPE" ]; then
		echo "this host is $MACHINE, and billet builds guests for x86_64 and aarch64 only" >&2
		exit 1
	fi
}


main() {
	need_root
	need_tools

	COMPONENTS=$("$SCRIPT_DIR/check-guest-component.sh" offered "$PLAN_FILE" | tr '\n' ' ')

	# BEFORE ANYTHING IS BUILT, because this file decides what goes in.
	verify_toolset

	prepare_github_credentials

	# ONE SPELLING PER DIRECTORY, before anything is derived from it: a trailing
	# slash or a `..` would otherwise give one workspace two locks and two machine
	# names, and a second build would clear the first one's workspace under it.
	WORK=$(realpath -m -- "$WORK")

	# THE TOKEN OUTSIDE THE WORKSPACE, before the workspace is cleared.
	credentials_outside_work || exit 1

	local rootfs="$WORK/rootfs" img="$WORK/$IMAGE_NAME.ext4"

	# THE WORKSPACE IS PROVED TO BE A WORKSPACE BEFORE IT IS DELETED. This runs as
	# root and WORK is an environment override, so `WORK=/var/lib/billet` -- or an
	# empty WORK, which makes this `rm -rf /rootfs` -- destroys unrelated state before
	# the build has done anything. A build script is not worth a recursive delete of
	# a directory nobody checked.
	#
	# The marker is what makes it safe on the SECOND run: a directory this script
	# created carries it, and anything else does not, so a typo names a directory
	# without one and stops here rather than being wiped.
	case "$WORK" in
		/*/*) ;;
		*)
			echo "WORK must be an absolute path at least two levels deep, not '$WORK'" >&2
			exit 1
			;;
	esac

	# THE DEFAULT PATH IS OURS BY CONSTRUCTION and needs no marker: it is this
	# script's own directory, named right here, and requiring proof of ownership for
	# it would mean every first run after this check was added fails on a workspace
	# an earlier run left behind. The check is about an OVERRIDE, which is where a
	# typo can name something that matters.
	# THE DEFAULT AS SPELLED, NOT AS RESOLVED: a symlink planted at the default
	# path resolves somewhere else, and that somewhere must prove it is a workspace
	# like any other override before it is deleted.
	if [ "$WORK" != "$WORK_DEFAULT" ] &&
		[ -e "$WORK" ] && [ ! -e "$WORK/.billet-guest-workspace" ]; then
		echo "WORK=$WORK exists and was not created by this script; refusing to delete it." >&2
		echo "Remove it yourself, or point WORK at a path this script may own." >&2
		exit 1
	fi

	# ONE BUILD PER WORKSPACE, TAKEN BEFORE ANYTHING IS UNMOUNTED OR DELETED.
	#
	# The publish lock is a cluster-wide lock on the IMAGE and is taken much later;
	# it says nothing about two builds on one machine sharing this directory. And
	# they cannot merely coexist: the first thing a build does is unmount whatever
	# is at $rootfs and recursively delete the workspace, so a second invocation
	# would tear the filesystem out from under a running first one and erase its
	# tree -- while the first keeps writing through a mountpoint that is gone.
	#
	# THE LOCK FILE IS OUTSIDE THE DIRECTORY IT PROTECTS, because the directory is
	# about to be deleted. A lock inside it is unlinked by the very `rm -rf` it
	# exists to serialize: the holder keeps a lock on a detached inode while the
	# next process creates a new file at the same path and locks that, and both run.
	# That is the failure this project already wrote down about the deployment lock
	# living in a cache directory.
	local lockfile="$WORK.lock"

	exec 9>"$lockfile"

	if ! flock -n 9; then
		echo "another build already holds $lockfile." >&2
		echo "" >&2
		echo "Two builds cannot share a workspace: this one would unmount the filesystem" >&2
		echo "the other is writing through and delete its tree. Wait for it, or run with" >&2
		echo "WORK pointing somewhere else." >&2
		exit 1
	fi

	# A MACHINE AN EARLIER RUN LEFT BOOTED ON THIS WORKSPACE GOES FIRST, WHATEVER
	# THIS RUN BUILDS: its filesystem is about to be unmounted and deleted, which
	# must not happen under a machine still writing to it. Its name is this
	# workspace's.
	BILLET_RI_MACHINE=$(runner_images_machine)
	export BILLET_RI_MACHINE
	if ! recover_runner_images "$rootfs"; then
		echo "an earlier build's machine on $rootfs could not be stopped; refusing to clear" >&2
		echo "the workspace under it" >&2
		exit 1
	fi

	clear_stale_mount "$rootfs"

	# AND EVERYTHING ELSE MOUNTED IN THE WORKSPACE, which a trial completion that
	# died leaves: the builder's own /dev and /run bound into an overlay there, which
	# a recursive delete would empty. --one-file-system as well, so a mount nothing
	# here knows about stops the delete at its edge.
	if ! unmount_under "$WORK"; then
		echo "refusing to clear $WORK while something is still mounted under it" >&2
		exit 1
	fi

	rm -rf --one-file-system "$WORK"
	mkdir -p "$rootfs"
	touch "$WORK/.billet-guest-workspace"

	# THE FILESYSTEM IS CREATED AND MOUNTED BEFORE ANYTHING IS INSTALLED, and the
	# build writes through it.
	#
	# THIS USED TO BE THE LAST STEP: the tree was assembled on the host and then
	# copied in with `mkfs.ext4 -d`. That is a second full copy of the image, and
	# at four gigabytes nobody noticed. At parity size it is the difference between
	# a build that fits on a runner and one that does not -- the tree and the image
	# are each tens of gigabytes, and only one of them has to exist at a time.
	#
	# It also makes the size limit surface WHERE IT IS CAUSED. Filling the
	# filesystem now fails inside the install step that overflowed it, naming that
	# package; the old shape failed at the very end, inside mkfs, describing only a
	# total that was too large for a number chosen an hour earlier.
	rm -f "$img"
	truncate -s "${SIZE_MB}M" "$img"
	mkfs.ext4 -q -F "$img"

	MOUNTED_ROOTFS="$rootfs"
	mount -o loop "$img" "$rootfs"

	echo "=== 1/6 base system (Ubuntu's cloud root filesystem) ==="
	install_cloud_base "$rootfs"

	echo "=== 2/6 GitHub's runner-images build ==="
	run_runner_images_build "$rootfs"


	echo "=== 3/6 the actions runner ==="
	# A DEDICATED, UNPRIVILEGED ACCOUNT. The runner refuses to run as root outright,
	# and a job that could write outside its own tree is a job that can rewrite the
	# agent that started it.
	chroot "$rootfs" /bin/bash -euxc "
		# THE ACCOUNT MAY EXIST ALREADY: the runner-images build creates it with
		# GitHub's uid for the step GitHub runs unprivileged.
		id runner >/dev/null 2>&1 || useradd --create-home --shell /bin/bash runner
		usermod -aG docker runner
		echo 'runner ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/runner
	"

	local tarball="actions-runner-$RUNNER_PLATFORM-$RUNNER_VERSION.tar.gz"

	# RETRIED, FOR THE REASON THE KERNEL FETCH IS. A sibling download of comparable
	# size died six minutes into a CI run with `curl: (92) HTTP/2 stream 1 was not
	# closed cleanly` and took an hour-long build with it. This one is a couple of
	# hundred megabytes over the same kind of link and had the same absence of
	# retries; it simply had not been unlucky yet.
	#
	# --retry-all-errors is the load-bearing flag: plain --retry covers http statuses
	# and timeouts but NOT curl-level transport faults, which is exactly what 92 is.
	curl -fsSL --http1.1 \
		--connect-timeout 20 --max-time 900 \
		--retry 5 --retry-delay 5 --retry-all-errors \
		-o "$WORK/$tarball" \
		"https://github.com/actions/runner/releases/download/v$RUNNER_VERSION/$tarball"

	# VERIFIED BEFORE IT IS UNPACKED. This is a binary fetched over the network that
	# will execute somebody's CI, so "it downloaded" is not the same as "it is the
	# release it claims to be".
	echo "$RUNNER_SHA256  $WORK/$tarball" | sha256sum -c -

	mkdir -p "$rootfs/home/runner/runner"
	tar -xzf "$WORK/$tarball" -C "$rootfs/home/runner/runner"
	install -m 0755 "$SCRIPT_DIR/../internal/guestassets/runner-service.sh" \
		"$rootfs/home/runner/runner/billet-runner-service"
	chroot "$rootfs" chown -R runner:runner /home/runner
	# The Actions cache hook later creates _work/_billet as root. GNU install gives
	# only the final path to -o/-g, so leaving _work absent makes that parent root-owned
	# and Runner.Worker cannot create _work/_temp after the privilege drop.
	chroot "$rootfs" install -d -m 0755 -o runner -g runner /home/runner/runner/_work

	# THE ENVIRONMENT A HOSTED RUNNER EXPORTS, in a file the agent reads.
	#
	# THROUGH A FILE, NOT THE AGENT'S OWN ARRAY, because the agent is baked in a
	# QUOTED heredoc -- deliberately, so nothing in it is interpolated -- which
	# means it cannot carry a value this build computed. Writing them here also
	# makes each one a fact about the image that was actually built rather than a
	# constant restated in a second place, which is how the guest contract nearly
	# drifted before it was read back out of the installed agent.
	#
	# ImageOS IS THE ONE THIRD-PARTY ACTIONS BRANCH ON. GitHub exports it on every
	# hosted runner, and actions that select a prebuilt binary by platform read it;
	# on a runner where it is unset they fall back to building from source, or
	# fail. It is NOT what setup-python uses -- that shells out to `lsb_release -i
	# -r -s` and falls back to /etc/os-release, which is worth stating because the
	# folklore says otherwise and would send the next reader to the wrong place.
	#
	# NOTHING IS EXPORTED FOR SOFTWARE THIS IMAGE DOES NOT CARRY. A JAVA_HOME
	# pointing at a directory that does not exist makes setup-java and every build
	# tool downstream fail in a way that names none of this, while an UNSET one
	# simply makes setup-java install a JDK. So each variable is written by the
	# step that installs the software it describes, never in advance of it.
	#
	# CREATED BEFORE THE TOOLCACHE, WHICH APPENDS TO IT.
	#
	# install_java_toolcache adds a JAVA_HOME_<version>_X64 line per JDK, so this
	# file has to exist first and must never be truncated afterwards. It was
	# created below, with `>`, AFTER the toolcache ran -- which silently discarded
	# every JAVA_HOME the JDKs had just written, leaving five JDKs installed and
	# unfindable. That is the exact failure the toolcache section warns about one
	# directory over, and nothing about a running image would have said so.
	# GITHUB'S SCRIPTS WROTE THE HOSTED ENVIRONMENT TO /etc/environment in the
	# runner-images build, and installed the toolcache; the agent passes the job
	# exactly what /etc/billet-image-env names, so it is that file's lines.
	write_image_env "$rootfs"

	# WHAT THIS IMAGE ACTUALLY CONTAINS, WRITTEN INTO THE IMAGE.
	#
	# The runner tarball ships no version file of its own -- measured: the release
	# gate reported "no .runner-version in the image; cannot cross-check the
	# manifest", which meant the manifest's runner version was taken entirely on
	# trust. A manifest is free to claim any version; nothing was checking that the
	# claim matched the binary.
	#
	# That gap matters because the version drives the thirty-day expiry check. An
	# image whose manifest says 2.336.0 while the disk carries something older would
	# be judged fresh and would stop being sent jobs on a date derived from the wrong
	# number.
	#
	# Written here rather than derived later, because this is the only point where
	# what-was-downloaded and what-was-installed are the same fact.
	cat >"$rootfs/etc/billet-image" <<IMAGEINFO
RUNNER_VERSION=$RUNNER_VERSION
BUILT_AT=$(date -u +%Y-%m-%dT%H:%M:%SZ)
IMAGEINFO

	echo "=== 4/6 the agent that reads the registration ==="
	install -m 0755 "$SCRIPT_DIR/../internal/guestassets/docker-cache.sh" \
		"$rootfs/usr/local/bin/billet-docker-cache"
	install -m 0755 "$SCRIPT_DIR/../internal/guestassets/actions-proxy.py" \
		"$rootfs/usr/local/bin/billet-actions-proxy"
	install -m 0755 "$SCRIPT_DIR/../internal/guestassets/dns-upstreams.py" \
		"$rootfs/usr/local/bin/billet-dns-upstreams"
	install -m 0755 "$SCRIPT_DIR/../internal/guestassets/exec-env.sh" \
		"$rootfs/usr/local/bin/billet-exec-env"
	# THE RUNNER'S JOB-COMPLETED HOOK, named only where the agent started the guest
	# monitor: it asks the monitor for its final batch before the job is recorded.
	install -D -m 0755 "$SCRIPT_DIR/../internal/guestassets/job-completed-hook.sh" \
		"$rootfs/usr/local/lib/billet/job-completed-hook.sh"
	# THE JOB-STARTED HOOK, named only where the agent started the terminal server: it says in
	# the job's log how to open a terminal in this VM.
	install -D -m 0755 "$SCRIPT_DIR/../internal/guestassets/job-started-hook.sh" \
		"$rootfs/usr/local/lib/billet/job-started-hook.sh"
	# THE DOCKER SHIM SITS AHEAD OF THE REAL CLIENT on the job's PATH and points a
	# build's BuildKit cache client at the adapter, which is what lets a workflow
	# that changed only `runs-on` export `type=gha` from a container-driver
	# builder. Installed twice: /usr/local/bin/docker is first on the runner's own
	# PATH, and /opt/billet/bin/docker is what the container hook bind-mounts into
	# a job container and the job hook prepends to GITHUB_PATH, so the shim is
	# first wherever a step runs and finds the image's client behind itself.
	# THE HOST'S COPY RUNS UNDER BASH: the runner's container hook calls it with
	# `docker exec -e INPUT_INCLUDE-HIDDEN-FILES`, and dash, Ubuntu's /bin/sh, drops
	# every variable whose name is not a shell identifier before the script runs
	# (#746). The bind-mounted copy stays on /bin/sh, for a job image without bash.
	sed '1s|^#!/bin/sh$|#!/bin/bash|' "$SCRIPT_DIR/../internal/guestassets/docker-shim.sh" \
		>"$rootfs/usr/local/bin/docker"
	chmod 0755 "$rootfs/usr/local/bin/docker"
	IFS= read -r shim_shebang <"$rootfs/usr/local/bin/docker"
	if [ "$shim_shebang" != "#!/bin/bash" ]; then
		echo "the host's docker shim starts '$shim_shebang', not #!/bin/bash" >&2
		exit 1
	fi
	install -D -m 0755 "$SCRIPT_DIR/../internal/guestassets/docker-shim.sh" \
		"$rootfs/opt/billet/bin/docker"

	# BILLET ITSELF, for the build caches: it is the go command's GOCACHEPROG and
	# Bazel's credential helper on a tier that enables them, and nothing starts it
	# otherwise. Built here from this very tree, with the newest go the toolcache
	# step just installed, because a hosted build runner has had its own go
	# removed to make room; the go command verifies every module against go.sum.
	install_guest_billet "$rootfs"

	# WHAT EACH DEPLOYMENT INSTALLS BEFORE IT IMPORTS THE IMAGE, the components
	# billet may not ship (#584).
	install_completer "$rootfs"

	# THE CONTAINER HOOK: GitHub's reference docker hook, pinned by version and
	# sha256 the way the runner is, behind a wrapper that adds one mount. The
	# runner runs it with its own node, so the guest needs no node of its own.
	install_container_hook "$rootfs"

	# THE NOTICES OF WHAT THE TEMPLATE INSTALLED outside apt, which the image
	# redistributes with it.
	install_image_notices "$rootfs"
	install -m 0755 /dev/stdin "$rootfs/usr/local/bin/billet-agent" <<'AGENT'
#!/bin/bash
# Read this microVM's runner registration out of the metadata service and start the
# runner with it.
#
# MMDS V2, WHICH IS WHY THERE IS A TOKEN STEP. Under V1 any process in the guest
# reads the metadata with a bare GET, so a workflow step could take the registration;
# V2 refuses one without a session token. billet configures V2 explicitly because the
# service's own default is V1.
#
# THE REGISTRATION NEVER TOUCHES A DISK AND NEVER TOUCHES A COMMAND LINE. It is read
# into a variable and exported, which is where the runner expects it; writing it to a
# file would leave a live credential for the job that follows to read.
set -euo pipefail

MMDS=169.254.169.254

log() { echo "billet-agent: $*" >&2; }

# THE ROUTE FIRST. The metadata service answers on a link-local address, and a guest
# with an address but no route to it fails in a way that reads like the service is
# down rather than like the guest never asked.
ip route replace "$MMDS/32" dev eth0 2>/dev/null || true

# NOT `[ x ] && { ... }` AS A STATEMENT, ANYWHERE BELOW. Under `set -e` an `&&` list
# whose left side is FALSE returns 1, and a compound command returning 1 outside a
# condition is exactly what `set -e` exits on — so the guard fires when the thing it
# guards against did NOT happen. The first version of this agent used that idiom
# twice: it exited silently at the line before it would have started the runner, and
# systemd still reported `Started billet-agent.service`, because Type=exec only means
# the process was executed. Every branch here is a full if/then/fi for that reason.
token=""

# THE LONGEST TOKEN THE SERVICE ISSUES (21600 seconds). The agent reads the
# runner's registration only after the Docker image store is attached, which can
# take minutes, and a five-minute token expired in that wait on 2026-10-03: every
# later read failed, the agent exited with "no command in the metadata", and the
# runner never connected (#320).
#
# A FUNCTION, because a guest released from its hold (below) is a fork restored from
# a snapshot, whose metadata service is a new VMM's: the token minted before the
# capture belongs to the golden's.
# mint_token gives up after a minute, unless asked until-answered: a guest released from
# its hold is never started again, so one that gave up would leave a workspace running
# with its checkout never mounted. Then it says so once and asks every five seconds.
mint_token() {
	local attempt=0
	while :; do
		attempt=$((attempt + 1))
		if token=$(curl -sf --connect-timeout 2 --max-time 5 -X PUT "http://$MMDS/latest/api/token" \
			-H "X-metadata-token-ttl-seconds: 21600" 2>/dev/null); then
			return 0
		fi

		if [ "$attempt" -ge 120 ]; then
			if [ "${1:-}" != until-answered ]; then
				log "the metadata service never answered"
				exit 1
			fi
			if [ "$attempt" -eq 120 ]; then
				log "the metadata service has not answered; asking again"
			fi
			sleep 5
			continue
		fi

		sleep 0.5
	done
}

mint_token

# remint asks for a fresh session token once, and keeps the one it has when the service
# does not answer: for a wait that outlives a token (21600 s), which a refused read is
# how the service says, and which must not end the agent as mint_token's give-up does.
remint() {
	local fresh
	if fresh=$(curl -sf --connect-timeout 2 --max-time 5 -X PUT "http://$MMDS/latest/api/token" \
		-H "X-metadata-token-ttl-seconds: 21600" 2>/dev/null); then
		token=$fresh
	fi
}

# A READ THAT GOT NO ANSWER IS ASKED AGAIN; AN ANSWER IS FINAL. On a loaded host the
# service can miss a five-second window, and on 2026-10-03 one missed read of the
# contract made a guest refuse as "older than this image": the agent exited, the
# runner never connected, and GitHub showed it offline. A timeout or a refused
# connection says nothing about the key, so the read is repeated for fetch_within
# seconds; an HTTP answer is the service's word and is never retried, except a 200
# whose body did not arrive whole. fetch returns 0 with the value, 3 when the service
# says the key does not exist, and 1 when it could not be read, so a caller can tell
# "billet did not send it" from "could not ask".
#
# ONE BUDGET FOR THE AGENT, NOT ONE PER KEY. A read that spends it leaves
# fetch_gave_up behind, and every later read is asked once until the service answers
# again; otherwise each of the half-dozen keys read after it would wait its own five
# minutes on a service that is gone. It is a file because fetch runs in a subshell,
# and it is removed here because a restarted agent is owed a whole budget again.
fetch_within=300
fetch_gave_up=/run/billet-metadata-unanswered
rm -f "$fetch_gave_up"

# BILLET_AGENT_FETCH_BEGIN
fetch() {
	local answer code got deadline
	deadline=$((SECONDS + fetch_within))
	if [ -e "$fetch_gave_up" ]; then
		deadline=$SECONDS
	fi
	while :; do
		got=0
		answer=$(curl -s --connect-timeout 2 --max-time 5 -w '\n%{http_code}' \
			-H "X-metadata-token: $token" "http://$MMDS/latest/meta-data/billet/$1") || got=$?
		code=${answer##*$'\n'}
		if [ "$code" = 200 ] && [ "$got" -eq 0 ]; then
			rm -f "$fetch_gave_up"
			# A VALUE NOT WRITTEN WHOLE IS NOT READ: a caller writing it to a file is told.
			printf '%s' "${answer%$'\n'*}" || return 1
			return 0
		fi
		if [ "$code" = 404 ]; then
			rm -f "$fetch_gave_up"
			return 3
		fi
		if [[ "$code" =~ ^[1-9][0-9][0-9]$ ]] && [ "$code" != 200 ]; then
			rm -f "$fetch_gave_up"
			log "the metadata service answered $code for $1"
			return 1
		fi
		if [ "$SECONDS" -ge "$deadline" ]; then
			: >"$fetch_gave_up"
			log "could not read $1 from the metadata service in ${fetch_within}s"
			return 1
		fi
		sleep 1
	done
}
# BILLET_AGENT_FETCH_END

# THE CONTRACT FIRST, BEFORE ANYTHING IS READ FROM IT.
#
# This agent is baked into a guest image that is published once and booted for
# months, while billet is upgraded independently — so the two CAN drift, and a
# billet that renamed a key would otherwise hand this script metadata it does not
# recognise. It would then find no registration, start no runner, and leave a microVM
# that booted perfectly and ran nothing.
#
# Refusing out loud is the whole point: the message names both versions, so the
# answer ("republish the image") is in the failure rather than in somebody's memory.
WANT_CONTRACT=10

# check_contract refuses a contract this image does not speak, or none, at once; one it
# could not read it refuses too, unless asked until-read, as a released guest is (for
# mint_token's reason), when it asks again after a fresh token, saying so once.
check_contract() {
	local contract contract_read unread=0
	while :; do
		contract_read=0
		if [ "$unread" -eq 0 ]; then
			contract=$(fetch contract) || contract_read=$?
		else
			contract=$(fetch contract 2>/dev/null) || contract_read=$?
		fi
		if [ "$contract_read" -eq 0 ] || [ "$contract_read" -eq 3 ] || [ "${1:-}" != until-read ]; then
			break
		fi
		if [ "$unread" -eq 0 ]; then
			log "could not read the metadata contract; asking again"
		fi
		unread=1
		remint
		sleep 5
	done

	if [ "$contract_read" -eq 3 ]; then
		log "this billet did not say which metadata contract it speaks; it is older than this image"
		exit 1
	fi

	if [ "$contract_read" -ne 0 ]; then
		log "could not read the metadata contract; the guest cannot start a runner without it"
		exit 1
	fi

	if [ "$contract" != "$WANT_CONTRACT" ]; then
		log "billet speaks metadata contract $contract and this image understands $WANT_CONTRACT"
		log "rebuild and republish the guest image with scripts/build-guest-image.sh"
		exit 1
	fi
}

check_contract

# A GOLDEN BUILD HOLDS HERE, BEFORE IT READS ANYTHING PER-LEASE (ADR-017, #508). Its
# node captures it at this hold, and every fork of the golden resumes here, so what a
# fork reads below (its registration, its registry mirrors and their authority, its
# cache endpoint and bearer, its monitor) is its own and never the golden's, and
# nothing below has run in the golden: dockerd is first started further down, after
# the mirrors are configured. `billet guest hold` answers the node on vsock and exits
# 0 only when a restore releases it, once the fork's own metadata is in place; then
# the token is minted again, since the metadata service is the fork's VMM's, and the
# contract read again. A hold that ends any other way runs nothing: a guest that
# carried on would run as the golden. An optional key, so not a contract change: a
# node that never sends it gets a guest that never holds.
#
# BILLET_AGENT_HOLD_BEGIN — the block between these markers is extracted and EXECUTED
# by TestTheAgentReadsNothingPerLeaseUntilItsHoldIsReleased.
hold_read=0
hold=$(fetch hold-for-capture) || hold_read=$?
# COULD NOT TELL IS NOT "NO HOLD": a golden build whose key went unread would carry
# on as a job and read a lease's values into the golden. Only an absent key (3) or an
# answer (0) goes on.
if [ "$hold_read" -ne 0 ] && [ "$hold_read" -ne 3 ]; then
	log "could not read whether this guest holds for a capture, so it runs nothing"
	exit 1
fi
if [ "$hold_read" -eq 0 ] && [ "$hold" = 1 ]; then
	# AN APPLICATION'S BUILD BUILDS BEFORE IT HOLDS (#518), and holds whatever became of it:
	# `billet guest golden build` removes any earlier record and records this attempt's
	# outcome, which the hold answers from, so a build that failed, or recorded nothing, is
	# answered unfit and never captured. Only an absent key is a plain build: one that could
	# not be read, or reads anything but 1, is run with nothing to build, which records it
	# unfit, and the guest holds as an application's rather than claiming the image alone.
	hold_args=()
	app_read=0
	app=$(fetch golden-application) || app_read=$?
	if [ "$app_read" -ne 3 ]; then
		hold_args=(--application)
		golden_read=0
		golden_repository='' golden_commit='' golden_digest='' golden_timeout=''
		if [ "$app_read" -ne 0 ] || [ "$app" != 1 ]; then
			golden_read=1
			log "could not read whether this golden build brings an application up, so it records itself unfit"
		else
			golden_repository=$(fetch golden-repository) || golden_read=$?
			golden_commit=$(fetch golden-commit) || golden_read=$?
			golden_digest=$(fetch golden-digest) || golden_read=$?
			golden_timeout=$(fetch golden-build-timeout) || golden_read=$?
		fi
		if [ "$golden_read" -ne 0 ]; then
			golden_repository='' golden_commit='' golden_digest='' golden_timeout=''
			log "could not read what this application's build is of, so it builds nothing"
		else
			log "building this application's golden before its hold"
		fi
		if ! "${GUEST_BILLET:-/usr/libexec/billet/billet}" guest golden build \
			--repository "$golden_repository" --commit "$golden_commit" \
			--digest "$golden_digest" --timeout "$golden_timeout"; then
			log "the application's build recorded nothing, so its hold answers it unfit"
			hold_args+=(--unrecorded)
		fi
	fi
	log "holding for a capture; nothing of a lease is read until this guest is released"
	if ! "${GUEST_BILLET:-/usr/libexec/billet/billet}" guest hold ${hold_args[@]+"${hold_args[@]}"}; then
		log "the hold ended without a release, so this guest runs nothing"
		exit 1
	fi
	log "released from the hold; reading this guest's own metadata"
	rm -f "$fetch_gave_up"
	mint_token until-answered
	check_contract until-read
fi
# BILLET_AGENT_HOLD_END

# A WORKSPACE RUNS NO RUNNER (ADR-017, #976). It is a fork of a golden released above,
# and what it needs of this agent is its checkout: a volume of its own the host
# attaches after the restore, by replacing cache slot 0 (/dev/vdb), whose placeholder
# is empty. The guest must not touch the slot before the host has replaced it, so it
# waits for checkout-bytes, which the host writes only after the swap succeeded, and
# then for the device to have exactly that size, which the empty placeholder never
# has. Only then is it formatted, when it holds no filesystem at all, and mounted where
# the host says (checkout-dir): /work/<owner>/<name>, one path per repository, the same
# in every workspace of it, so the agent's conversations and memory, which it keys by
# the working directory, build up across them (#517). Anything else mounts nothing: a
# workspace without its checkout is better than one whose checkout is the golden's
# placeholder. An optional key, so not a contract change: an agent that predates it
# finds no registration and stops.
checkout_dev=/dev/vdb
checkout_size=/sys/block/vdb/size
# checkout_root prefixes the path the host names; empty here, a test's own directory in
# the tests that execute this.
checkout_root=
# workspace_checkout is where mount_checkout mounted the checkout, empty until it has.
workspace_checkout=
# NO BOUND ON THE WAIT FOR THE HOST (0): a node that died between the restore and the
# attach may come back after any time and attach then, and an agent that had given up
# would leave that workspace running with its checkout attached and never mounted.
# Waiting is harmless; an answer that is not "not yet" still refuses at once.
checkout_within=0
checkout_settle=30

# BILLET_AGENT_WORKSPACE_BEGIN
# read_checkout_dir asks the host where the checkout is mounted until it is answered,
# after a fresh token each time, and refuses a path that is not /work/<owner>/<name>
# by the host's rule, or none.
read_checkout_dir() {
	local dir dir_read unread=0
	while :; do
		dir_read=0
		if [ "$unread" -eq 0 ]; then
			dir=$(fetch checkout-dir) || dir_read=$?
		else
			dir=$(fetch checkout-dir 2>/dev/null) || dir_read=$?
		fi
		if [ "$dir_read" -eq 0 ] || [ "$dir_read" -eq 3 ]; then
			break
		fi
		if [ "$unread" -eq 0 ]; then
			log "could not read where the checkout is mounted; asking again"
		fi
		unread=1
		remint
		sleep 5
	done
	if [ "$dir_read" -eq 3 ]; then
		log "the host named no directory for the checkout, so it is not mounted"
		return 1
	fi
	# THE HOST'S RULE, workspace.CheckoutDir: lower-cased GitHub characters, and no
	# half of "." or "..".
	if ! [[ "$dir" =~ ^/work/[a-z0-9._-]{1,100}/[a-z0-9._-]{1,100}$ ]]; then
		log "the host named a directory for the checkout that is not /work/<owner>/<name>, so it is not mounted"
		return 1
	fi
	case "$dir/" in
	*/./* | */../*)
		log "the host named a directory for the checkout that climbs, so it is not mounted"
		return 1
		;;
	esac
	printf '%s' "$dir"
}

mount_checkout() {
	local bytes checkout_dir deadline found got pause sectors type unanswered
	# WHERE, BEFORE THE DEVICE IS TOUCHED: a path refused mounts nothing.
	if ! checkout_dir=$(read_checkout_dir); then
		return 1
	fi
	checkout_dir=$checkout_root$checkout_dir
	deadline=$((SECONDS + checkout_within))
	unanswered=0
	while :; do
		got=0
		pause=1
		# QUIET AFTER THE FIRST READ THAT GOT NO ANSWER, for the workload loop's reason.
		if [ "$unanswered" -eq 0 ]; then
			bytes=$(fetch checkout-bytes) || got=$?
		else
			bytes=$(fetch checkout-bytes 2>/dev/null) || got=$?
		fi
		if [ "$got" -eq 0 ]; then
			break
		fi
		# A READ THAT GOT NO ANSWER IS ASKED AGAIN, like "not yet", after a fresh session
		# token: the service is the fork's VMM's, which a node restarting may leave
		# unanswered for a while, and a wait without a bound outlives the token it began
		# with, which the service then refuses. Said once a run, and asked more slowly.
		if [ "$got" -ne 3 ]; then
			if [ "$unanswered" -eq 0 ]; then
				log "could not read whether the host attached the checkout; asking again"
			fi
			unanswered=1
			pause=5
			remint
		else
			unanswered=0
		fi
		if [ "$checkout_within" -gt 0 ] && [ "$SECONDS" -ge "$deadline" ]; then
			log "the host did not attach the checkout in ${checkout_within}s, so it is not mounted"
			return 1
		fi
		sleep "$pause"
	done
	if ! [[ "$bytes" =~ ^[1-9][0-9]{0,17}$ ]]; then
		log "the host named no usable size for the checkout, so it is not mounted"
		return 1
	fi
	# THE DEVICE THE HOST ATTACHED, NOT THE PLACEHOLDER: the virtio config change that
	# announces the new capacity is asynchronous, so the size is waited for.
	deadline=$((SECONDS + checkout_settle))
	while :; do
		sectors=$(cat "$checkout_size" 2>/dev/null) || sectors=0
		if [[ "$sectors" =~ ^[0-9]+$ ]] && [ $((sectors * 512)) -eq "$bytes" ]; then
			break
		fi
		if [ "$SECONDS" -ge "$deadline" ]; then
			log "$checkout_dev never reached the checkout's $bytes bytes, so it is not mounted"
			return 1
		fi
		sleep 0.2
	done
	# blkid -p ANSWERS 2 FOR A DEVICE WITH NOTHING ON IT, AND FOR ONE IT COULD NOT READ
	# (measured: thinpool's realpool_test.go and guestassets' docker_cache_test.go), so
	# exit 2 alone would format a user's checkout over one failed read. A device is
	# formatted only once its first MiB, where every filesystem blkid names and ext4's
	# superblock live, reads back whole and all zeros, which a fresh volume does; a read
	# that fails, or anything written there, formats nothing.
	found=0
	type=$(blkid -p -o value -s TYPE "$checkout_dev" 2>/dev/null) || found=$?
	if [ "$found" -eq 2 ]; then
		blank=0
		cmp -s -n 1048576 "$checkout_dev" /dev/zero || blank=$?
		# cmp ANSWERS 1 FOR A DIFFERENCE AND 2 FOR A READ IT COULD NOT MAKE: either is no
		# proof of a blank device.
		if [ "$blank" -ne 0 ]; then
			log "the checkout is not proved blank (cmp answered $blank), so it is neither formatted nor mounted"
			return 1
		fi
		log "formatting the new checkout"
		if ! mkfs.ext4 -q -E nodiscard -L billet-checkout "$checkout_dev"; then
			log "could not format the checkout"
			return 1
		fi
		type=ext4
	elif [ "$found" -ne 0 ]; then
		log "could not tell whether the checkout holds a filesystem, so it is not mounted"
		return 1
	fi
	if [ "$type" != ext4 ]; then
		log "the checkout holds something other than ext4, so it is not mounted"
		return 1
	fi
	# EVERY STEP CHECKED: this runs inside `if !`, where errexit does not.
	if ! mkdir -p "$checkout_dir"; then
		log "could not make $checkout_dir"
		return 1
	fi
	if ! mount -o noatime "$checkout_dev" "$checkout_dir"; then
		log "could not mount the checkout"
		return 1
	fi
	if ! chown runner:runner "$checkout_dir"; then
		log "the checkout is mounted, but could not be given to the runner account"
		return 1
	fi
	log "the checkout is mounted at $checkout_dir"
	workspace_checkout=$checkout_dir
}

# WHAT THIS GUEST RUNS IS ASKED UNTIL IT IS ANSWERED, after a fresh session token each
# time: the agent is never started again, so a workspace's agent that gave up here would
# leave its checkout unmounted for the workspace's whole life, and a job's that waits
# runs nothing either way. Said once a run, and asked every five seconds.
# THE DELIVERY STAGE: the one place anything is handed to a workspace's guest (#976), a
# credential home and model credentials (#513) and a repository token (#1001), each a
# kind of `deliveries`; a workspace's secrets (#1008) are pushed to the receiver its hold
# started (billet-guest-secrets.service), never named here, so an agent that predates
# them reads the same list it always did. It runs first in the workspace's branch,
# after the hold's release, which comes only once the fork's barrier made it unique
# (#938, /run/billet/unique), and the workload check, before the checkout or anything of
# the workspace runs. Each kind's issue adds its own here, received only on a fork its
# hold marked unique; a kind this guest does not receive is refused, and no key, or an
# empty list, delivers nothing. A read that got no answer is asked again, for the
# workload's reason.
#
# THE KINDS ARE NAMED BY THE HOST, BYTE FOR BYTE (provider.WorkspaceDeliveries'
# KindsDocument), and compared whole, so nothing here parses what the host wrote. The
# repository token (#1001) is the one kind: the host pushes the token itself to the
# secrets' receiver, which holds it in /run/billet/secrets as the runner account's alone,
# never in the metadata (#1191), only once it has recorded the fork proved unique and
# released, and git reads it fresh through `billet guest repository-token`
# (configure_git), so receiving it is knowing it comes, on a fork made unique.
receive_deliveries() {
	local deliveries deliveries_read unread=0
	while :; do
		deliveries_read=0
		if [ "$unread" -eq 0 ]; then
			deliveries=$(fetch deliveries) || deliveries_read=$?
		else
			deliveries=$(fetch deliveries 2>/dev/null) || deliveries_read=$?
		fi
		if [ "$deliveries_read" -eq 0 ] || [ "$deliveries_read" -eq 3 ]; then
			break
		fi
		if [ "$unread" -eq 0 ]; then
			log "could not read what is delivered to this workspace; asking again"
		fi
		unread=1
		remint
		sleep 5
	done
	if [ "$deliveries_read" -eq 3 ] || [ "$deliveries" = "[]" ]; then
		return 0
	fi
	if [ "$deliveries" = '[{"kind":"repository-token"}]' ]; then
		if [ ! -e "${BILLET_UNIQUE_MARK:-/run/billet/unique}" ]; then
			log "this workspace was sent its repository token on a fork not marked unique, so it is not received"
			return 1
		fi
		log "this workspace receives its repository token from its host"
		return 0
	fi
	log "this workspace was sent deliveries of a kind this guest does not receive"
	return 1
}

# BILLET_GUEST_WORKSPACE_HOME_BEGIN
# THE OWNER'S HOME (#513, ADR-017), which this guest's receiver mounted at
# /var/lib/billet/home when its host pushed it, once the fork was proved unique and before
# the host named the checkout's size, so it is there by the time the checkout is; checked
# by the coding agent's start, the one thing that reads it. The host
# says one comes by its kind (home), never its key. A home the host said comes that is not
# mounted starts no coding agent: one whose configuration landed on the guest's own disk
# would sign its owner in where no other workspace sees it. A read that got no answer is
# asked again after a fresh token, as the terminal's is.
# workspace_home is empty for a workspace with no home, 1 for one whose home is mounted,
# and missing for one whose home is not.
workspace_home=
check_home() {
	local home home_read fstype
	while :; do
		home_read=0
		home=$(fetch home 2>/dev/null) || home_read=$?
		if [ "$home_read" -eq 0 ] || [ "$home_read" -eq 3 ]; then
			break
		fi
		remint
		sleep 5
	done
	if [ "$home_read" -eq 3 ]; then
		return 0
	fi
	# THE MOUNT'S OWN FILESYSTEM, as the kernel names it: a directory of the guest's disk
	# is not the owner's home, whatever is in it.
	# AN NFS HOME (#1178) IS ITS NODE'S TUNNEL AT THE GUEST'S GATEWAY, and the kernel names
	# its filesystem nfs.
	fstype=$(stat -f -c %T "${BILLET_HOME_MOUNT:-/var/lib/billet/home}" 2>/dev/null) || fstype=
	if { [ "$home" = cephfs ] && [ "$fstype" = ceph ]; } || { [ "$home" = nfs ] && [ "$fstype" = nfs ]; }; then
		workspace_home=1
		log "the owner's home is mounted"
	else
		workspace_home=missing
		log "the host said this workspace has a home, and it is not mounted, so no coding agent starts"
	fi
}
# BILLET_GUEST_WORKSPACE_HOME_END

# BILLET_GUEST_WORKSPACE_PERSIST_BEGIN
# THE DIRECTORIES THE OWNER'S HOME PERSISTS (#1339), linked from the runner account's ~ into
# the home once it is mounted and before anything of the owner's starts (the terminal, the
# coding agent), so a tool's sign-in, such as the AWS CLI's SSO cache at ~/.aws/sso, reaches
# every workspace of the owner. The host names them (home-persist, a JSON array) beside the
# home's kind; billet links them AS THE ACCOUNT, NEVER ROOT, so nothing in the account's own
# ~ becomes root's, keeping anything the account already has at a path. No such key asks
# nothing; a home that is not mounted links nothing (billet holds the home to its mount, so
# nothing here touches it); and a link that cannot be made is said and the workspace goes
# on. BOUNDED, since what runs before the checkout service and the terminal must end: a
# hard-mounted home whose node's tunnel stalls would otherwise hold them for as long. billet
# runs under timeout, which alone signals it and its own process group (never a pid this
# shell polls, which bash may reap and the kernel reuse), and ends by the bound and its kill's
# grace whatever billet does, in the background writing to a file of root's on the guest's
# own /run, never a pipe this shell waits to close. This shell signals nothing, and stops its
# wait ten seconds past that, a backstop for a timeout that never ends. Only a whole line
# billet wrote is an outcome: an entry with none by then, or with a line cut short, is
# unknown. A read that got no answer is asked again after a fresh token, as the home's is.
persist_home() {
	local billet=${GUEST_BILLET:-/usr/libexec/billet/billet} persist persist_read persist_line persist_status
	local persist_out=${BILLET_PERSIST_OUT:-/run/billet/persist.out} persist_pid persist_waited=0
	# THE BOUND, one decimal number of seconds both timeout and this shell read alike: anything
	# else (1m, 060, 0) is the default.
	local persist_bound=${BILLET_PERSIST_BOUND:-60}
	if ! [[ "$persist_bound" =~ ^[1-9][0-9]{0,3}$ ]]; then
		persist_bound=60
	fi
	if [ ! -x "$billet" ]; then
		return 0
	fi
	while :; do
		persist_read=0
		persist=$(fetch home-persist 2>/dev/null) || persist_read=$?
		if [ "$persist_read" -eq 0 ] || [ "$persist_read" -eq 3 ]; then
			break
		fi
		remint
		sleep 5
	done
	if [ "$persist_read" -ne 0 ] || [ -z "$persist" ]; then
		return 0
	fi
	# A FILE OF ITS OWN, made new, 0600, in root's /run: nothing an earlier start left is read as
	# this one's.
	if ! mkdir -p "${persist_out%/*}" || ! rm -f "$persist_out" ||
		! (umask 077 && set -o noclobber && : >"$persist_out"); then
		log "the directories the owner's home persists were not linked: their outcome could not be written"
		return 0
	fi
	timeout -k 5 "$persist_bound" setpriv --reuid=runner --regid=runner --init-groups \
		--inh-caps=-all -- env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
		"$billet" guest home persist --entries "$persist" >"$persist_out" 2>&1 &
	persist_pid=$!
	persist_status=
	# PAST timeout'S OWN BOUND AND ITS KILL'S GRACE, so a run that ends is waited for; a pid
	# reused meanwhile only keeps this waiting to the limit, never signalled.
	while :; do
		if ! kill -0 "$persist_pid" 2>/dev/null; then
			persist_status=0
			wait "$persist_pid" || persist_status=$?
			break
		fi
		if [ "$persist_waited" -ge "$((persist_bound + 15))" ]; then
			break
		fi
		sleep 1
		persist_waited=$((persist_waited + 1))
	done
	# ONLY A WHOLE LINE OF AN OUTCOME'S SHAPE IS ONE: anything else billet wrote (its error, or
	# what a full /run joined to a line cut short) is said as of no entry. A last line with no
	# newline is one cut short (billet writes each whole): said as that, never as the outcome
	# it begins like, which may name another entry.
	local LC_ALL=C persist_outcome='^(persisted [A-Za-z0-9._/-]+|not persisted [A-Za-z0-9._/-]+: (exists|link_in_path|failed))$'
	while IFS= read -r persist_line; do
		if [ -z "$persist_line" ]; then
			continue
		elif [[ "$persist_line" =~ $persist_outcome ]]; then
			log "$persist_line" || true
		else
			log "billet said, of no entry: $persist_line" || true
		fi
	done <"$persist_out" || log "what billet said of the directories the owner's home persists could not be read"
	if [ -n "${persist_line:-}" ]; then
		log "billet's last line was cut short, so it says nothing of its entry: $persist_line"
	fi
	if ! rm -f "$persist_out"; then
		log "what billet said of the directories the owner's home persists could not be removed"
	fi
	if [ -z "$persist_status" ]; then
		log "billet was not seen to end, so an entry of the owner's home's persisted directories with no whole line above is unknown"
	elif [ "$persist_status" -eq 124 ] || [ "$persist_status" -eq 137 ]; then
		log "billet was ended before it finished (status $persist_status), so an entry of the owner's home's persisted directories with no whole line above is unknown"
	elif [ "$persist_status" -ne 0 ]; then
		log "billet ended with status $persist_status, so an entry of the owner's home's persisted directories with no whole line above is unknown"
	fi
}
# BILLET_GUEST_WORKSPACE_PERSIST_END

# BILLET_GUEST_WORKSPACE_AGENT_BEGIN
# THE CODING AGENT (#1151, ADR-017), last of what a workspace starts, so one that fails
# costs its owner nothing else: in tmux, as the runner account, in the checkout, under
# Remote Control titled by the workspace's name, on the conversation the host names or a
# new one, its configuration in the owner's home where one is mounted. Only where the
# image carries it (the claude-code component its deployment accepted), only with a name
# from the host, and never where a home was said to come and is not mounted. It is started
# by a unit of its own (billet-guest-coding-agent.service), which keeps its tmux server in
# a cgroup of its own after the start returns: one left in this agent's would be ended
# with it. The start's request, written here for that unit, is root's and names no secret;
# the guest's billet checks the name and the conversation. A failure is said, and the
# workspace goes on. --no-block, because nothing here waits on it; restart, not start, since
# this runs once in a fork, and a unit a golden left active (exited) would take a start as
# done.
start_agent() {
	local billet=${GUEST_BILLET:-/usr/libexec/billet/billet} name name_read conversation conversation_read
	local request=${BILLET_AGENT_REQUEST:-/run/billet/agent-start.json} home=false resume=false resume_read resume_value
	# NO REQUEST BUT THIS START'S: one a golden or an earlier start left would otherwise be
	# read by a restart of the unit whatever this start decides, and one that cannot be
	# removed starts no agent.
	if ! rm -f "$request" "$request.tmp" "$request.prompt"; then
		log "an earlier coding agent's request could not be removed, so no coding agent starts"
		return 0
	fi
	if [ ! -x "$billet" ] || [ -z "$workspace_checkout" ]; then
		return 0
	fi
	if [ ! -x "${BILLET_AGENT_CLAUDE:-/usr/local/bin/claude}" ]; then
		log "this image carries no coding agent (its deployment accepts no claude-code component), so none starts"
		return 0
	fi
	# THE HOME IS CHECKED HERE, for the agent alone: a read of it that waits holds the agent
	# back, never the terminal or the secrets' placement before it.
	check_home
	if [ "$workspace_home" = missing ]; then
		return 0
	fi
	while :; do
		name_read=0
		name=$(fetch workspace-name 2>/dev/null) || name_read=$?
		if [ "$name_read" -eq 0 ] || [ "$name_read" -eq 3 ]; then
			break
		fi
		remint
		sleep 5
	done
	if [ "$name_read" -eq 3 ]; then
		log "the host named no workspace for the coding agent's session, so none starts"
		return 0
	fi
	while :; do
		conversation_read=0
		conversation=$(fetch agent-conversation 2>/dev/null) || conversation_read=$?
		if [ "$conversation_read" -eq 0 ] || [ "$conversation_read" -eq 3 ]; then
			break
		fi
		remint
		sleep 5
	done
	if [ "$workspace_home" = 1 ]; then
		home=true
	fi
	if [ "$conversation_read" -ne 0 ]; then
		conversation=
	fi
	# A NAMED CONVERSATION IS BEGUN UNDER BILLET'S ID, OR RESUMED where the host says so
	# (agent-resume=1, #1037); absent is a new one.
	if [ -n "$conversation" ]; then
		while :; do
			resume_read=0
			resume_value=$(fetch agent-resume 2>/dev/null) || resume_read=$?
			if [ "$resume_read" -eq 0 ] || [ "$resume_read" -eq 3 ]; then
				break
			fi
			remint
			sleep 5
		done
		if [ "$resume_read" -eq 0 ] && [ "$resume_value" = 1 ]; then
			resume=true
		fi
	fi
	# WHAT A SCHEDULED RUN'S AGENT IS ASKED (#1321), only where its conversation begins:
	# optional keys, absent for every workspace a person opened, asked again after a fresh
	# token when the read gets no answer, as the conversation is. The prompt is read into a
	# file and from it whole, since $(...) drops its trailing newlines.
	local prompt="$request.prompt" prompt_read=3 mode="" mode_read=3
	if ! (umask 077 && : >"$prompt"); then
		log "the coding agent's prompt could not be written, so it does not start"
		return 0
	fi
	if [ -n "$conversation" ] && [ "$resume" = false ]; then
		while :; do
			prompt_read=0
			fetch agent-prompt >"$prompt" 2>/dev/null || prompt_read=$?
			if [ "$prompt_read" -eq 0 ] || [ "$prompt_read" -eq 3 ]; then
				break
			fi
			remint
			sleep 5
		done
		while [ "$prompt_read" -eq 0 ]; do
			mode_read=0
			mode=$(fetch agent-permission-mode 2>/dev/null) || mode_read=$?
			if [ "$mode_read" -eq 0 ] || [ "$mode_read" -eq 3 ]; then
				break
			fi
			remint
			sleep 5
		done
	fi
	if [ "$prompt_read" -ne 0 ] && ! : >"$prompt"; then
		log "the coding agent's prompt could not be written, so it does not start"
		return 0
	fi
	if [ "$mode_read" -ne 0 ]; then
		mode=
	fi
	if ! jq -n --arg checkout "$workspace_checkout" --arg name "$name" --arg conversation "$conversation" \
		--argjson home "$home" --argjson resume "$resume" --rawfile prompt "$prompt" --arg mode "$mode" \
		'{checkout: $checkout, name: $name} + (if $conversation == "" then {} else {conversation: $conversation} end) +
			(if $resume then {resume: true} else {} end) + (if $home then {home: true} else {} end) +
			(if $prompt == "" then {} else {prompt: $prompt} end) +
			(if $mode == "" then {} else {permission_mode: $mode} end)' >"$request.tmp" ||
		! chmod 0644 "$request.tmp" || ! mv -f "$request.tmp" "$request"; then
		if ! rm -f "$request.tmp"; then
			log "what was written of the coding agent's start could not be removed"
		fi
		log "the coding agent's start could not be written, so it does not start"
		rm -f "$prompt"
		return 0
	fi
	if ! rm -f "$prompt"; then
		log "the coding agent's prompt could not be removed after its start was written"
	fi
	if systemctl restart --no-block billet-guest-coding-agent.service 2>/dev/null; then
		log "starting the coding agent"
	else
		log "the coding agent did not start"
	fi
}
# BILLET_GUEST_WORKSPACE_AGENT_END

# BILLET_GUEST_WORKSPACE_CLONE_BEGIN
# THE CLONE (#1150): a new workspace's checkout is its repository, cloned at the ref its
# owner asked for, once the checkout is mounted and before anything of the owner's runs
# (its secrets' files, the browser, the terminal, the agent), so they all find it. The
# host asks with checkout-clone, written before it said the checkout's size, so a key
# absent now is final: a fork, whose checkout is its source's copy, or a host that asks
# none. The request reaches billet on stdin, never in its argv, and git asks the
# credential helper configure_git named for the token, which nothing here reads. The
# status service starts first, so the host can ask while the clone runs; whatever became
# of the clone, the workspace goes on, its checkout empty when it was refused. A read
# that got no answer is asked again after a fresh token, as the workload's is.
clone_checkout() {
	local billet=${GUEST_BILLET:-/usr/libexec/billet/billet} clone clone_read unread=0
	if [ ! -x "$billet" ] || [ -z "$workspace_checkout" ]; then
		return 0
	fi
	while :; do
		clone_read=0
		if [ "$unread" -eq 0 ]; then
			clone=$(fetch checkout-clone) || clone_read=$?
		else
			clone=$(fetch checkout-clone 2>/dev/null) || clone_read=$?
		fi
		if [ "$clone_read" -eq 0 ] || [ "$clone_read" -eq 3 ]; then
			break
		fi
		if [ "$unread" -eq 0 ]; then
			log "could not read whether this workspace's repository is to be cloned; asking again"
		fi
		unread=1
		remint
		sleep 5
	done
	# AN EMPTY REQUEST IS ONE ITS HOST WITHDREW, which asks no clone.
	if [ "$clone_read" -eq 3 ] || [ -z "$clone" ]; then
		return 0
	fi
	if ! systemctl start --no-block billet-guest-clone.service 2>/dev/null; then
		log "the clone's status service did not start, so its host cannot be told what became of the clone"
	fi
	log "cloning the workspace's repository into its checkout; the terminal starts once it ends"
	if ! printf '%s' "$clone" | "$billet" guest clone run --checkout "$workspace_checkout"; then
		log "what became of the clone could not be recorded"
	fi
	# AND STARTED AGAIN ONCE IT HAS ENDED: a start that queued nothing the first time would
	# leave the host asking for good about a clone that has long ended.
	if ! systemctl start --no-block billet-guest-clone.service 2>/dev/null; then
		log "the clone's status service did not start, so its host cannot be told what became of the clone"
	fi
}
# BILLET_GUEST_WORKSPACE_CLONE_END

# BILLET_GUEST_WORKSPACE_FORK_BEGIN
# THE FORK (#1150): a fork's checkout is its source's, copied from a view of it once the
# fork's own checkout is mounted and before anything of the owner's runs, so they all find
# it. The host asks with checkout-fork, written after it put the view in the second cache
# slot (/dev/vdc) and before it said the checkout's size, so a key absent now is final: a
# create, or a resume. The view is the source's checkout as it was held, a filesystem the
# source's kernel shaped, so it is mounted read-only, its journal not replayed (noload),
# with no device, setuid or program of it honoured, under a directory root alone reaches;
# billet copies it by descriptor, following no link, and it is let go of at once. A view
# that does not mount is said so through the copy, which then finds none. Whatever became
# of the copy, the workspace goes on, its checkout empty when it was refused; its host
# reads what became of it from the clone's status service, which starts first.
fork_checkout() {
	local billet=${GUEST_BILLET:-/usr/libexec/billet/billet} fork fork_read unread=0
	local view_root=${GUEST_FORK_VIEW:-/run/billet/fork-view} view_device=${GUEST_FORK_DEVICE:-/dev/vdc} waited=0
	local state view mounted
	if [ ! -x "$billet" ] || [ -z "$workspace_checkout" ]; then
		return 0
	fi
	while :; do
		fork_read=0
		if [ "$unread" -eq 0 ]; then
			fork=$(fetch checkout-fork) || fork_read=$?
		else
			fork=$(fetch checkout-fork 2>/dev/null) || fork_read=$?
		fi
		if [ "$fork_read" -eq 0 ] || [ "$fork_read" -eq 3 ]; then
			break
		fi
		if [ "$unread" -eq 0 ]; then
			log "could not read whether this workspace is a fork; asking again"
		fi
		unread=1
		remint
		sleep 5
	done
	if [ "$fork_read" -eq 3 ] || [ -z "$fork" ]; then
		return 0
	fi
	if ! systemctl start --no-block billet-guest-clone.service 2>/dev/null; then
		log "the clone's status service did not start, so its host cannot be told what became of the fork's copy"
	fi
	# A COPY THAT ALREADY ENDED IN THIS BOOT (an agent run again) is said as it is and the view
	# never mounted again: its host may be taking the view's device away on that answer. Only
	# a copy its record says is pending (none recorded being pending) goes on, read as the
	# status service reads it; a record that cannot be read stops the run.
	if ! state=$("$billet" guest clone outcome 2>/dev/null); then
		log "what became of an earlier copy cannot be read, so the view is not mounted"
		return 0
	fi
	if [ "$state" != pending ]; then
		log "the fork's copy already ended in this boot, so the view is not mounted again"
		return 0
	fi
	# THE VIEW'S DEVICE, which the host swapped into the slot before it asked, given a moment
	# for the guest's kernel to see its size: the slot is the golden's from boot, an empty
	# placeholder until the swap, so a device that is there proves nothing.
	while [ "$(cat "/sys/class/block/${view_device##*/}/size" 2>/dev/null || echo 0)" = 0 ] &&
		[ "$waited" -lt 30 ]; do
		sleep 1
		waited=$((waited + 1))
	done
	# A VIEW ONLY FROM THE MOUNT THIS MADE, under a directory root alone reaches; anything
	# short of that hands the copy a path that names nothing, so it says it could not read
	# the view, and never copies what a directory happened to hold.
	view=/nonexistent/billet-fork-view
	# THE VIEW'S DIRECTORY, MADE FIRST under a root only root reaches: one that cannot be made
	# stops the run, the copy left pending.
	if ! mkdir -p -m 0700 "$view_root" || ! chmod 0700 "$view_root" || ! mkdir -p "$view_root/view"; then
		log "the fork's view has nowhere to be mounted, so nothing is copied now"
		return 0
	fi
	# AN EARLIER RUN'S MOUNT, from an agent that ended before it let go, is let go of first.
	# WHETHER IT IS MOUNTED, three ways, always asked of the directory itself: mountpoint
	# answers 0 for a mount point, which is let go of, 32 for a directory that is none, and
	# anything else (1 for a path it could not read) for neither, which stops the run as a
	# mount that will not let go, the copy left pending, since any outcome said now would have
	# its device taken from under that mount (util-linux 2.39.3, measured 2026-12-02).
	mounted=0
	mountpoint -q "$view_root/view" 2>/dev/null || mounted=$?
	# AN EARLIER MOUNT LET GO OF ONLY ON PROOF: asked again once its unmount answered, since a
	# mount left under it would hold the device past what the copy then says.
	if [ "$mounted" -eq 0 ]; then
		mounted=1
		if umount "$view_root/view" 2>/dev/null; then
			mounted=0
			mountpoint -q "$view_root/view" 2>/dev/null || mounted=$?
		fi
	fi
	if [ "$mounted" -ne 32 ]; then
		log "an earlier run's view could not be unmounted, or told apart from one, so nothing is copied now"
		return 0
	fi
	# THE VIEW, PROVED NOT MOUNTED, mounted now; one that will not mount hands the copy a path
	# that names nothing, so it says it could not read the view, but only once the directory is
	# proved no mount point again: a mount that failed may still have left the device mounted
	# (mount killed after the kernel attached it), and is let go of first.
	if mount -t ext4 -o ro,noload,nosuid,nodev,noexec "$view_device" "$view_root/view" 2>/dev/null; then
		view="$view_root/view"
	else
		mounted=0
		mountpoint -q "$view_root/view" 2>/dev/null || mounted=$?
		if [ "$mounted" -eq 0 ] && umount "$view_root/view" 2>/dev/null; then
			mounted=0
			mountpoint -q "$view_root/view" 2>/dev/null || mounted=$?
		fi
		if [ "$mounted" -ne 32 ]; then
			log "the fork's view did not mount and could not be proved let go of, so nothing is copied now"
			return 0
		fi
		log "the fork's view did not mount, so nothing is copied from it"
	fi
	log "copying the source's checkout into the fork's; the terminal starts once it ends"
	if ! printf '%s' "$fork" | "$billet" guest clone fork --view "$view" --checkout "$workspace_checkout"; then
		log "what became of the fork's copy could not be recorded"
	fi
	# THE COPY LETS GO OF THE VIEW BEFORE IT SAYS WHAT BECAME OF IT; one it could not is let
	# go of here.
	if [ "$view" = "$view_root/view" ] && mountpoint -q "$view" 2>/dev/null && ! umount "$view" 2>/dev/null; then
		log "the fork's view could not be unmounted"
	fi
	if ! systemctl start --no-block billet-guest-clone.service 2>/dev/null; then
		log "the clone's status service did not start, so its host cannot be told what became of the fork's copy"
	fi
}
# BILLET_GUEST_WORKSPACE_FORK_END

# BILLET_GUEST_SECRETS_PLACE_BEGIN
# place_secrets places the links to the workspace's secret files once its checkout is
# mounted (#1008, ADR-043), before the browser engine and the terminal, the first things
# of the owner's a workspace runs: the values are already held in memory, pushed by the
# node before it named the checkout's size, and each file of the checkout is a link to
# its value, never the value. A guest without billet, or a branch with no checkout
# mounted, places nothing; one that could not place every file says so and goes on, its
# files missing rather than its workspace.
place_secrets() {
	if [ ! -x "${GUEST_BILLET:-/usr/libexec/billet/billet}" ] || [ -z "$workspace_checkout" ]; then
		return 0
	fi
	if "${GUEST_BILLET:-/usr/libexec/billet/billet}" guest secrets place --checkout "$workspace_checkout"; then
		log "placed the workspace's secret files"
	else
		log "the workspace's secret files were not all placed"
	fi
}
# BILLET_GUEST_SECRETS_PLACE_END

# BILLET_GUEST_BROWSER_START_BEGIN
# THE BROWSER ENGINE (#1021, ADR-042), when the host asks for it with guest-browser=1,
# started by a workspace's branch after its deliveries and its checkout, and by a browser
# session's (#1022), so never in a job's guest nor before a golden's capture; and the
# engine itself starts no Chrome until the fork's hold made it unique. Chrome's path is
# taken first and waited for, so it is root's before anything of the fork's owner runs;
# the engine's unit then starts --no-block, because nothing here waits on it, and a guest
# whose engine did not start goes on; the node finds out by asking the engine.
# A READ THAT GOT NO ANSWER IS ASKED AGAIN after a fresh token, as the workload is: only
# an answer, or the key's absence, ends the wait, so an expired token never leaves a
# guest that asked for its browser without one.
start_browser_engine() {
	local guest_browser guest_browser_read
	if [ -x "${GUEST_BILLET:-/usr/libexec/billet/billet}" ]; then
		while :; do
			guest_browser_read=0
			guest_browser=$(fetch guest-browser 2>/dev/null) || guest_browser_read=$?
			if [ "$guest_browser_read" -eq 0 ] || [ "$guest_browser_read" -eq 3 ]; then
				break
			fi
			remint
			sleep 5
		done
		if [ "$guest_browser_read" -eq 0 ] && [ "$guest_browser" = 1 ]; then
			# CHROME'S PATH IS TAKEN FIRST, AND WAITED FOR (#1022): the image keeps GitHub's
			# modes, which leave Chrome's directory writable by every account, and this runs
			# as root before anything of the fork's owner does, so no account but root's has
			# had it since. The engine starts either way: a path that could not be taken is
			# one its own check refuses Chrome on, which it answers as no Chrome, so its node
			# ends the fork rather than waiting on an engine that never listens.
			if ! "${GUEST_BILLET:-/usr/libexec/billet/billet}" guest browser harden; then
				log "Chrome's path could not be taken, so the browser engine will run no Chrome"
			fi
			if systemctl start --no-block billet-guest-browser.service 2>/dev/null; then
				log "started the browser engine"
			else
				log "the browser engine did not start"
			fi
		fi
	fi
}
# BILLET_GUEST_BROWSER_START_END

# GIT ASKS BILLET FOR GITHUB'S CREDENTIALS IN EVERY WORKSPACE (#1001): the helper answers
# only for the workspace's own repository, from the token its host keeps in the secrets'
# receiver (#1191) and replaces before it expires, and refuses while there is none, so
# git asks no other helper, and a token given later by a renewal is used as one given at
# the start is.
# useHttpPath, because without the path git asks the helper alike for every github.com
# repository. A failure is said and passed over: the checkout must still mount, and the
# owner can set the two keys by hand.
configure_git() {
	local billet=${GUEST_BILLET:-/usr/libexec/billet/billet}
	if [ ! -x "$billet" ]; then
		log "billet is not in this guest, so git is not told to ask it for the repository's token"
		return 0
	fi
	if git config --system --replace-all credential.https://github.com.helper "!$billet guest repository-token" &&
		git config --system --replace-all credential.https://github.com.useHttpPath true; then
		log "git asks billet for the repository's token"
	else
		log "git could not be told to ask billet for the repository's token; set it by hand"
	fi
}

# BILLET_GUEST_GIT_IDENTITY_BEGIN
# GIT COMMITS AS THE WORKSPACE'S OWNER (#1521): their GitHub login, and GitHub's noreply
# address for their account, <id>+<login>@users.noreply.github.com, so a commit is theirs
# on GitHub without billet knowing their email, and an unattended run's agent commits
# without asking. The system's level, the lowest: an identity in the workspace account's
# ~/.gitconfig or in the repository's own config wins. The id is held to GitHub's, and
# the login to what billet takes for one (CheckLogin's, and the underscore a managed
# user's carries), in the C locale so the match is bytes; one absent, unread or
# malformed sets none, says so, and clears any identity left on this disk, so it is
# never another's. A failure is said and passed over: the checkout must still mount.
configure_git_identity() {
	local login="" id="" read_login=0 read_id=0 LC_ALL=C
	login=$(fetch owner) || read_login=$?
	id=$(fetch owner-id) || read_id=$?
	if [ "$read_login" -ne 0 ] || [ "$read_id" -ne 0 ] ||
		[ "${#login}" -gt 39 ] || ! [[ "$login" =~ ^[A-Za-z0-9_][A-Za-z0-9_-]*$ ]] ||
		! [[ "$id" =~ ^[1-9][0-9]{0,18}$ ]]; then
		log "git is given no identity: the owner's login or id was absent, unread or not GitHub's"
		git config --system --unset-all user.name >/dev/null 2>&1 || true
		git config --system --unset-all user.email >/dev/null 2>&1 || true
		return 0
	fi
	if git config --system --replace-all user.name "$login" &&
		git config --system --replace-all user.email "$id+$login@users.noreply.github.com"; then
		log "git commits as $login"
	else
		log "git could not be given the owner's identity; set it by hand"
	fi
}
# BILLET_GUEST_GIT_IDENTITY_END

# NO PREVIEW URLS BUT THIS WORKSPACE'S, before it reads what it runs, which may wait: a
# fork restored from another workspace's snapshot holds that workspace's in /run, which
# its application must never read as its own, and a guest that turns out to be no
# workspace's keeps none (BILLET_GUEST_WORKSPACE_PREVIEWS writes them). One that cannot
# be removed ends nothing here, and that block then writes nothing over it.
if ! rm -f "${BILLET_PREVIEWS_DIR:-/run/billet}/previews.json" "${BILLET_PREVIEWS_DIR:-/run/billet}/previews.env" \
	"${BILLET_PREVIEWS_DIR:-/run/billet}/.previews.json.tmp" "${BILLET_PREVIEWS_DIR:-/run/billet}/.previews.env.tmp"; then
	log "an earlier workspace's preview URLs could not be removed"
fi
# NOR WHICH WORKSPACE IT IS BUT THIS ONE'S, for the same reason and as early
# (BILLET_GUEST_WORKSPACE_DESCRIPTOR writes them); one that cannot be removed ends nothing
# here, and that block then writes nothing, so no part of an earlier one passes for this.
descriptor_unclean=0
if ! rm -f "${BILLET_DESCRIPTOR_DIR:-/run/billet}/workspace.json" "${BILLET_DESCRIPTOR_DIR:-/run/billet}/workspace.env" \
	"${BILLET_DESCRIPTOR_DIR:-/run/billet}/.workspace.json.tmp" "${BILLET_DESCRIPTOR_DIR:-/run/billet}/.workspace.env.tmp"; then
	descriptor_unclean=1
	log "an earlier workspace's description of itself could not be removed"
fi
workload_unread=0
while :; do
	workload_read=0
	# QUIET AFTER THE FIRST: fetch says its own failure, and the loop says once that it
	# asks again.
	if [ "$workload_unread" -eq 0 ]; then
		workload=$(fetch workload) || workload_read=$?
	else
		workload=$(fetch workload 2>/dev/null) || workload_read=$?
	fi
	if [ "$workload_read" -eq 0 ] || [ "$workload_read" -eq 3 ]; then
		break
	fi
	if [ "$workload_unread" -eq 0 ]; then
		log "could not read what this guest runs; asking again"
	fi
	workload_unread=1
	remint
	sleep 5
done
# BILLET_AGENT_BROWSER_BEGIN
# A BROWSER SESSION RUNS NO RUNNER, TAKES NO CHECKOUT AND SERVES NO TERMINAL (#1022): a
# fork of a browser golden released above, proved unique by its hold, whose host asks for
# its engine with guest-browser=1. It is handed nothing, and reads nothing of a job's or a
# workspace's; the node starts its browser over the engine's control port.
if [ "$workload_read" -eq 0 ] && [ "$workload" = browser ]; then
	start_browser_engine
	exit 0
fi
# BILLET_AGENT_BROWSER_END
if [ "$workload_read" -eq 0 ] && [ "$workload" = workspace ]; then
	if ! receive_deliveries; then
		exit 1
	fi
	configure_git
	configure_git_identity
	if ! mount_checkout; then
		exit 1
	fi
	# NO AGENT REQUEST BUT THIS FORK'S, cleared before the terminal or anything of the
	# owner's starts, so a restart of the agent's unit never reads one left from before. One
	# that cannot be removed ends nothing here: start_agent removes it again, and starts no
	# agent if it cannot.
	if ! rm -f "${BILLET_AGENT_REQUEST:-/run/billet/agent-start.json}" "${BILLET_AGENT_REQUEST:-/run/billet/agent-start.json}.tmp"; then
		log "an earlier coding agent's request could not be removed"
	fi
	# BILLET_GUEST_WORKSPACE_DESCRIPTOR_BEGIN
	# WHICH WORKSPACE THIS IS (#518), where the workspace's own scripts read it and tell
	# that they run in a billet workspace: workspace.env, a BILLET_WORKSPACE_ID,
	# BILLET_WORKSPACE_NAME, BILLET_REPOSITORY, BILLET_CHECKOUT and BILLET_GOLDEN_ID line
	# each, then workspace.json, {"workspace", "name", "repository", "checkout", "golden"},
	# last, so its presence says both are there; a name or a golden the host names none of
	# is left out of both. Written from this guest's own metadata once its checkout is
	# mounted, and only naming the directory it was mounted at, so a guest that says it is
	# a workspace has its checkout where it says; what an earlier workspace left was removed
	# before the guest read what it runs. Every value is held to the host's grammar, and
	# one outside it, anything left at either name, or a removal of what an earlier one left
	# that failed, writes neither. A read that got no
	# answer is asked again after a fresh token, in this shell, so the token it mints is the
	# one every later read uses.
	descriptor_dir=${BILLET_DESCRIPTOR_DIR:-/run/billet}
	descriptor_value=
	descriptor_read() {
		local got
		while :; do
			got=0
			descriptor_value=$(fetch "$1" 2>/dev/null) || got=$?
			if [ "$got" -eq 0 ] || [ "$got" -eq 3 ]; then
				break
			fi
			remint
			sleep 5
		done
		[ "$got" -eq 0 ]
	}
	descriptor_ok=1
	descriptor_workspace= descriptor_repository= descriptor_checkout= descriptor_name= descriptor_golden=
	if descriptor_read workspace; then descriptor_workspace=$descriptor_value; else descriptor_ok=0; fi
	if descriptor_read repository; then descriptor_repository=$descriptor_value; else descriptor_ok=0; fi
	if descriptor_read checkout-dir; then descriptor_checkout=$descriptor_value; else descriptor_ok=0; fi
	if descriptor_read workspace-name; then descriptor_name=$descriptor_value; fi
	if descriptor_read golden; then descriptor_golden=$descriptor_value; fi
	# THE REPOSITORY'S CHECKOUT, lower-cased in ASCII as the host does (strings.ToLower over
	# GitHub's characters), whatever the shell's locale; none when that cannot be told.
	if ! descriptor_lower=$(printf '%s' "$descriptor_repository" | LC_ALL=C tr 'A-Z' 'a-z'); then
		descriptor_lower=
	fi
	# THE HOST'S GRAMMAR FOR EACH: an id is 32 lower-case hex digits, a name a DNS label,
	# a repository owner/name in GitHub's characters, and the checkout the directory
	# mount_checkout mounted, /work/<owner>/<name> by workspace.CheckoutDir's rule, which is
	# the repository's own, lower-cased; and nothing at any name this writes, which a rename
	# would move a file into.
	if [ "$descriptor_ok" -eq 1 ] && [ "$descriptor_unclean" -eq 0 ] &&
		[[ "$descriptor_workspace" =~ ^[0-9a-f]{32}$ ]] &&
		[[ "$descriptor_repository" =~ ^[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100}$ ]] &&
		[[ "$descriptor_checkout" =~ ^/work/[a-z0-9._-]{1,100}/[a-z0-9._-]{1,100}$ ]] &&
		[[ "$descriptor_checkout/" != */./* && "$descriptor_checkout/" != */../* ]] &&
		[ -n "$workspace_checkout" ] && [ "$checkout_root$descriptor_checkout" = "$workspace_checkout" ] &&
		[ -n "$descriptor_lower" ] && [ "/work/$descriptor_lower" = "$descriptor_checkout" ] &&
		{ [ -z "$descriptor_name" ] || [[ "$descriptor_name" =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]]; } &&
		{ [ -z "$descriptor_golden" ] || [[ "$descriptor_golden" =~ ^[0-9a-f]{32}$ ]]; } &&
		[ ! -e "$descriptor_dir/workspace.json" ] && [ ! -L "$descriptor_dir/workspace.json" ] &&
		[ ! -e "$descriptor_dir/workspace.env" ] && [ ! -L "$descriptor_dir/workspace.env" ] &&
		[ ! -e "$descriptor_dir/.workspace.json.tmp" ] && [ ! -L "$descriptor_dir/.workspace.json.tmp" ] &&
		[ ! -e "$descriptor_dir/.workspace.env.tmp" ] && [ ! -L "$descriptor_dir/.workspace.env.tmp" ]; then
		# THE ENVIRONMENT WHOLE, then written in one write whose status is the verdict.
		descriptor_env="BILLET_WORKSPACE_ID=$descriptor_workspace"$'\n'
		if [ -n "$descriptor_name" ]; then
			descriptor_env+="BILLET_WORKSPACE_NAME=$descriptor_name"$'\n'
		fi
		descriptor_env+="BILLET_REPOSITORY=$descriptor_repository"$'\n'
		descriptor_env+="BILLET_CHECKOUT=$descriptor_checkout"$'\n'
		if [ -n "$descriptor_golden" ]; then
			descriptor_env+="BILLET_GOLDEN_ID=$descriptor_golden"$'\n'
		fi
		if mkdir -p "$descriptor_dir" &&
			printf '%s' "$descriptor_env" >"$descriptor_dir/.workspace.env.tmp" &&
			jq -n -c --arg workspace "$descriptor_workspace" --arg name "$descriptor_name" \
				--arg repository "$descriptor_repository" --arg checkout "$descriptor_checkout" \
				--arg golden "$descriptor_golden" \
				'{workspace: $workspace, name: $name, repository: $repository, checkout: $checkout, golden: $golden}
					| with_entries(select(.value != ""))' >"$descriptor_dir/.workspace.json.tmp" &&
			chmod 0644 "$descriptor_dir/.workspace.env.tmp" "$descriptor_dir/.workspace.json.tmp" &&
			mv -f "$descriptor_dir/.workspace.env.tmp" "$descriptor_dir/workspace.env" &&
			mv -f "$descriptor_dir/.workspace.json.tmp" "$descriptor_dir/workspace.json"; then
			log "wrote which workspace this is"
		else
			if ! rm -f "$descriptor_dir/.workspace.json.tmp" "$descriptor_dir/.workspace.env.tmp" \
				"$descriptor_dir/workspace.json" "$descriptor_dir/workspace.env"; then
				log "what was written of which workspace this is could not be removed"
			fi
			log "which workspace this is was not written"
		fi
	else
		log "which workspace this is was not written: the host named it in a form the guest does not take, or an earlier one could not be removed"
	fi
	# BILLET_GUEST_WORKSPACE_DESCRIPTOR_END
	clone_checkout
	fork_checkout
	place_secrets
	persist_home
	# BILLET_GUEST_WORKSPACE_CHECKOUT_START_BEGIN
	# WHAT THE CHECKOUT HOLDS (#1039): the service that answers the host what the checkout
	# holds that is nowhere else, which a removal its owner asks without discard is refused or
	# carried out on, and that holds the checkout's writes while the host stops the VM. Root;
	# its unit names the fixed link the terminal's unit names, which this block points at the
	# checkout as the terminal's does, so nothing the metadata says is written into a unit.
	# Started whatever guest-attach says, only once the checkout is mounted, and --no-block;
	# one that does not start leaves every removal without discard refused, never the branch.
	if [ -x "${GUEST_BILLET:-/usr/libexec/billet/billet}" ] && [ -n "$workspace_checkout" ]; then
		checkout_link=${BILLET_ATTACH_LINK:-/run/billet/checkout}
		if mkdir -p "${checkout_link%/*}" && { [ -L "$checkout_link" ] || [ ! -e "$checkout_link" ]; } &&
			ln -sfn "$workspace_checkout" "$checkout_link" &&
			[ "$(readlink "$checkout_link")" = "$workspace_checkout" ] &&
			systemctl start --no-block billet-guest-checkout.service 2>/dev/null; then
			log "started the checkout service"
		else
			log "the checkout service did not start, so a removal without discard is refused"
		fi
	fi
	# BILLET_GUEST_WORKSPACE_CHECKOUT_START_END
	start_browser_engine
	# BILLET_GUEST_WORKSPACE_ATTACH_START_BEGIN
	# THE TERMINAL (#511, ADR-040), when the host asks with guest-attach=1, which a
	# workspace's host always does: the server a job's guest runs, as the runner account
	# that owns the checkout, its shell starting in the checkout. Its unit names a fixed
	# link, which this block points at the checkout, so nothing the metadata says is
	# written into a unit. After the checkout is mounted, so a fork whose checkout failed
	# serves no terminal, and never before a golden's capture, which is no workspace.
	# --no-block, because nothing here waits on it; the node finds out by asking.
	# A READ THAT GOT NO ANSWER IS ASKED AGAIN after a fresh token, as the browser's is.
	if [ -x "${GUEST_BILLET:-/usr/libexec/billet/billet}" ] && [ -n "$workspace_checkout" ]; then
		while :; do
			guest_attach_read=0
			guest_attach=$(fetch guest-attach 2>/dev/null) || guest_attach_read=$?
			if [ "$guest_attach_read" -eq 0 ] || [ "$guest_attach_read" -eq 3 ]; then
				break
			fi
			remint
			sleep 5
		done
		if [ "$guest_attach_read" -eq 0 ] && [ "$guest_attach" = 1 ]; then
			attach_link=${BILLET_ATTACH_LINK:-/run/billet/checkout}
			# THE LINK, AND NOTHING ELSE, AT ITS PATH: a directory there would take the link
			# inside it, and the terminal would start somewhere else; what the link names is
			# read back before the terminal starts.
			if mkdir -p "${attach_link%/*}" && { [ -L "$attach_link" ] || [ ! -e "$attach_link" ]; } &&
				ln -sfn "$workspace_checkout" "$attach_link" &&
				[ "$(readlink "$attach_link")" = "$workspace_checkout" ] &&
				systemctl start --no-block billet-guest-attach-workspace.service 2>/dev/null; then
				log "started the terminal server"
			else
				log "the terminal server did not start"
			fi
		fi
	fi
	# BILLET_GUEST_WORKSPACE_ATTACH_START_END
	# BILLET_GUEST_WORKSPACE_PREVIEWS_BEGIN
	# EACH PREVIEW'S URL (#511, ADR-040), as a browser opens it, written where the
	# workspace's application can read it to name its own origin: previews.json, the list as
	# the host gave it, and previews.env, a BILLET_PREVIEW_URL_<port>=<url> line for each.
	# Written afresh at every start from this guest's own metadata, and removed first: a fork
	# restored from another workspace's snapshot holds that workspace's files in /run until
	# this runs, and one whose host names none keeps none. A list that is not ports and
	# origins alone is written nowhere. A read that got no answer is asked again after a
	# fresh token, as the terminal's is.
	previews_dir=${BILLET_PREVIEWS_DIR:-/run/billet}
	while :; do
		previews_read=0
		previews=$(fetch previews 2>/dev/null) || previews_read=$?
		if [ "$previews_read" -eq 0 ] || [ "$previews_read" -eq 3 ]; then
			break
		fi
		remint
		sleep 5
	done
	if ! rm -f "$previews_dir/previews.json" "$previews_dir/previews.env" "$previews_dir/.previews.json.tmp" \
		"$previews_dir/.previews.env.tmp"; then
		log "an earlier workspace's preview URLs could not be removed"
	fi
	if [ "$previews_read" -eq 0 ]; then
		# ONE VALUE, judged whole and written from: jq's status is its last value's, so a
		# second value could pass a first that failed. Anchored with \A and \z, since jq's
		# $ also matches before a final line break. The node holds a URL to the same
		# expression (provider.previewOriginGrammar). NOTHING AT ANY NAME THIS WRITES, which
		# a rename would move a file into and a redirection would follow: what could not be
		# removed above is written over by nothing.
		if [ ! -e "$previews_dir/previews.json" ] && [ ! -L "$previews_dir/previews.json" ] &&
			[ ! -e "$previews_dir/previews.env" ] && [ ! -L "$previews_dir/previews.env" ] &&
			[ ! -e "$previews_dir/.previews.json.tmp" ] && [ ! -L "$previews_dir/.previews.json.tmp" ] &&
			[ ! -e "$previews_dir/.previews.env.tmp" ] && [ ! -L "$previews_dir/.previews.env.tmp" ] &&
			jq -e -s '
			length == 1 and (.[0] |
				type == "array" and length <= 64 and
				all(.[]; type == "object" and keys == ["port", "url"] and
					(.port | type == "number" and . == floor and . >= 1 and . <= 65535) and
					(.url | type == "string" and
						test("\\Ahttps?://[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?(?::[1-9][0-9]{0,4})?\\z") and
						(([capture(":(?<port>[0-9]+)\\z")][0].port // "0") | tonumber) <= 65535)) and
				([.[].port] | unique | length) == length)
		' >/dev/null 2>&1 <<<"$previews" &&
			mkdir -p "$previews_dir" &&
			jq -c -s '.[0]' <<<"$previews" >"$previews_dir/.previews.json.tmp" &&
			jq -r -s '.[0][] | "BILLET_PREVIEW_URL_\(.port)=\(.url)"' <<<"$previews" >"$previews_dir/.previews.env.tmp" &&
			chmod 0644 "$previews_dir/.previews.json.tmp" "$previews_dir/.previews.env.tmp" &&
			mv -f "$previews_dir/.previews.json.tmp" "$previews_dir/previews.json" &&
			mv -f "$previews_dir/.previews.env.tmp" "$previews_dir/previews.env"; then
			log "wrote the workspace's preview URLs"
		else
			if ! rm -f "$previews_dir/.previews.json.tmp" "$previews_dir/.previews.env.tmp" \
				"$previews_dir/previews.json" "$previews_dir/previews.env"; then
				log "what was written of the preview URLs could not be removed"
			fi
			log "the workspace's preview URLs were not written"
		fi
	fi
	# BILLET_GUEST_WORKSPACE_PREVIEWS_END
	# BILLET_GUEST_WORKSPACE_STACK_START_BEGIN
	# THE APPLICATION'S STACK (#518): a workspace restored from an application's golden, whose
	# build recorded the declaration it was built from, starts its checkout services once its
	# checkout, its secrets and its previews' URLs are in place, as a unit of its own and
	# --no-block, so nothing here, the terminal and the agent included, waits on it. What
	# became of the stack is the guest's word in /run/billet/stack.json, which decides
	# nothing; one that does not start leaves the workspace as it is. The unit names the
	# fixed checkout link, so nothing the metadata says is written into it.
	if [ -x "${GUEST_BILLET:-/usr/libexec/billet/billet}" ] && [ -n "$workspace_checkout" ] &&
		[ -f "${BILLET_GOLDEN_SPEC:-/var/lib/billet/golden-application.json}" ]; then
		if systemd-run --unit=billet-golden-start.service --collect --quiet --no-block \
			"${GUEST_BILLET:-/usr/libexec/billet/billet}" guest golden start 2>/dev/null; then
			log "started the application's stack"
		else
			log "the application's stack was not started"
		fi
	fi
	# BILLET_GUEST_WORKSPACE_STACK_START_END
	# BILLET_GUEST_WORKSPACE_AGENT_STATE_START_BEGIN
	# WHAT THE CODING AGENT IS DOING (#1324): the service that answers the host whether the
	# agent's session is up and what its hooks last recorded, the guest's word. Root, read
	# only, started in every workspace before the agent's own start, whether or not an agent
	# starts, so its host is told none started rather than nothing; --no-block, and one that
	# does not start leaves the host's read unknown, never the workspace's start.
	# AND ITS SUPERVISOR (#1391), which starts the agent again after a crash and says what it
	# decided: started after the service, under the same conditions, outside the agent's unit.
	# NO ATTEMPT, NO SUPERVISION, NO RESTART AND NO RECORD BUT THIS WORKSPACE'S: a fork's /run is
	# its snapshot's, whose source's attempt, what its supervisor decided or was waiting on and
	# its records would be answered as this workspace's agent, started or not. The attempt goes first, so a record
	# left behind is no attempt's. rm names each link, never its target; anything that cannot
	# be removed starts no service to answer it, and no supervisor.
	agent_dir=${BILLET_AGENT_DIR:-/run/billet/agent}
	agent_attempt=${BILLET_AGENT_ATTEMPT_FILE:-/run/billet/agent-attempt}
	agent_supervision=${BILLET_AGENT_SUPERVISION_FILE:-/run/billet/agent-supervision}
	agent_restart=${BILLET_AGENT_RESTART_FILE:-/run/billet/agent-restart}
	# AND THE ATTEMPT AN OWNER'S START BEGAN, AND THAT START (#1462): a snapshot's, mid-start or
	# not, is never this workspace's.
	agent_lineage=${BILLET_AGENT_LINEAGE_FILE:-/run/billet/agent-lineage}
	agent_owner_start=${BILLET_AGENT_OWNER_START_FILE:-/run/billet/agent-owner-start}
	# AND A SCHEDULED RUN'S FINISH ITS GUEST LATCHED (#1464): a snapshot's is another run's.
	agent_finished=${BILLET_AGENT_FINISHED_FILE:-/run/billet/agent-finished}
	# EACH RECORD BY ITS OWN rm, AND ONLY A RECORD'S NAME (state.json, state.<32 hex>.json or
	# exit.<32 hex>.json, as the agent's start judges one): no argument list a full directory
	# could overflow, and no file of the account's that is not a record. Each rm's own status
	# is the verdict: find's -delete answers 0 on macOS for what it could not remove.
	# A DIRECTORY THAT CANNOT BE LISTED IS NOT AN EMPTY ONE: a glob says neither, so ls is
	# asked first. The digits spelled out, in the C locale, so a range takes nothing Go's
	# rule would not.
	clear_agent_records() {
		local record LC_ALL=C
		if [ -e "$agent_dir" ] && ! ls -A -- "$agent_dir" >/dev/null 2>&1; then
			return 1
		fi
		for record in "$agent_dir"/state.json "$agent_dir"/state.*.json "$agent_dir"/exit.*.json; do
			[[ ${record##*/} =~ ^(state(\.[0123456789abcdef]{32})?|exit\.[0123456789abcdef]{32})\.json$ ]] || continue
			rm -f -- "$record" || return 1
		done
	}
	if [ -x "${GUEST_BILLET:-/usr/libexec/billet/billet}" ]; then
		if ! rm -f -- "$agent_attempt" || ! rm -f -- "$agent_supervision" "$agent_restart" "$agent_lineage" \
			"$agent_owner_start" "$agent_finished" || ! clear_agent_records; then
			log "an earlier attempt or record of the coding agent's state could not be removed, so its state service and its supervisor do not start"
		else
			if systemctl start --no-block billet-guest-agent-state.service 2>/dev/null; then
				log "started the coding agent's state service"
			else
				log "the coding agent's state service did not start, so its host cannot tell what it is doing"
			fi
			if systemctl start --no-block billet-guest-agent-supervise.service 2>/dev/null; then
				log "started the coding agent's supervisor"
			else
				log "the coding agent's supervisor did not start, so an agent that crashes is not started again"
			fi
		fi
	fi
	# BILLET_GUEST_WORKSPACE_AGENT_STATE_START_END
	start_agent
	exit 0
fi
# BILLET_AGENT_WORKSPACE_END

jit_read=0
jit=$(fetch jit-config) || jit_read=$?

if [ "$jit_read" -eq 3 ]; then
	log "no registration in the metadata"
	exit 1
fi

if [ "$jit_read" -ne 0 ]; then
	log "could not read the registration from the metadata"
	exit 1
fi

if ! name=$(fetch runner-name); then
	name=unknown
fi

registry_mirrors_ca_path=/opt/billet/registry-mirrors-ca.pem
docker_certs_dir=/etc/docker/certs.d

# PULL-THROUGH CACHES ARE SITE-LOCAL AND PUBLIC. The Docker daemon can redirect
# Docker Hub through its supported registry-mirrors setting. BuildKit consumes
# all three upstream mappings later through the runner environment; Docker Engine
# has no equivalent per-registry setting for ghcr.io or quay.io.
registry_mirrors_json=""
if candidate=$(fetch registry-mirrors 2>/dev/null); then
	if jq -e '
		def origin:
			type == "string" and
			test("^https://[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?(?::[1-9][0-9]{0,4})?$") and
			(if test(":[0-9]+$") then (split(":")[-1] | tonumber) <= 65535 else true end);
		type == "object" and
		keys == ["docker.io", "ghcr.io", "quay.io"] and
		all(.[]; origin) and
		([.[]] | unique | length) == 3
	' >/dev/null 2>&1 <<<"$candidate"; then
		registry_mirrors_json=$candidate
		docker_mirror=$(jq -r '.["docker.io"]' <<<"$registry_mirrors_json")
		# Merge ONLY onto the existing config read successfully. Replacing an
		# unreadable daemon.json with {} would discard the baked-in storage-driver,
		# containerd-snapshotter and bip -- breaking the cache mount and the pinned
		# gateway -- for the sake of one optional setting. On any read failure the
		# file is left untouched and the job pulls directly. (cat in the `if` keeps
		# set -e from exiting the agent on that failure.)
		if daemon_base=$(cat /etc/docker/daemon.json 2>/dev/null) && [ -n "$daemon_base" ] &&
			rendered=$(jq -c --arg mirror "$docker_mirror" \
				'if type == "object" then . + {"registry-mirrors": [$mirror]} else error("not an object") end' \
				<<<"$daemon_base") && printf '%s\n' "$rendered" >/run/billet-docker-daemon.json &&
			install -m 0644 /run/billet-docker-daemon.json /etc/docker/daemon.json; then
			:
		else
			log "the Docker Hub mirror could not be configured; this job will pull directly upstream"
		fi
	else
		log "billet supplied invalid registry-mirror metadata; this job will pull directly upstream"
	fi
fi

# A MIRROR NO PUBLIC AUTHORITY SIGNS COMES WITH THE AUTHORITY THAT DOES, trusted
# for that mirror alone and never in the system store: a job's clients keep the
# trust they had, and the key behind it can sign for nothing else this guest
# reaches. Docker reads certs.d at each pull, and only Docker Hub's mirror is
# dockerd's; the builder action gives BuildKit the same file for all three.
# Anything that fails here leaves a mirror the guest cannot verify, which dockerd
# and BuildKit both pass over for the registry (measured 2026-11-04).
#
# BILLET_REGISTRY_MIRROR_TRUST_BEGIN — the block between these markers is
# extracted and EXECUTED against a fake metadata fetch by
# TestTheAgentTrustsAMirrorsAuthorityForThatMirrorAlone.
registry_mirrors_ca_file=""
if [ -n "$registry_mirrors_json" ] &&
	mirror_ca=$(fetch registry-mirrors-ca-pem 2>/dev/null) && [ -n "$mirror_ca" ]; then
	if printf '%s\n' "$mirror_ca" >"$registry_mirrors_ca_path" &&
		chmod 0644 "$registry_mirrors_ca_path" &&
		install -d -m 0755 "$docker_certs_dir/${docker_mirror#https://}" &&
		install -m 0644 "$registry_mirrors_ca_path" "$docker_certs_dir/${docker_mirror#https://}/ca.crt"; then
		registry_mirrors_ca_file=$registry_mirrors_ca_path
	else
		log "the registry mirrors' authority could not be installed; this job will pull directly upstream"
	fi
fi
# BILLET_REGISTRY_MIRROR_TRUST_END

# THE DOCKER IMAGE STORE IS ATTACHED BEFORE THE RUNNER, because service containers
# are pulled before the first workflow step and an action is therefore too late.
# Slot zero is reserved for it; ordinary sticky disks use the remaining four. The
# shared helper uses the same node API on Firecracker and EC2.
cache_endpoint=""
cache_token=""
buildkit_cache_mount_limit_bytes=""

if cache_endpoint=$(fetch cache-endpoint 2>/dev/null) &&
	cache_token=$(fetch cache-token 2>/dev/null) &&
	buildkit_cache_mount_limit_bytes=$(fetch buildkit-cache-mount-limit-bytes 2>/dev/null) &&
	[ -n "$cache_endpoint" ] && [ -n "$cache_token" ] &&
	[[ "$buildkit_cache_mount_limit_bytes" =~ ^[1-9][0-9]*$ ]]; then
	export BILLET_CACHE_ENDPOINT="$cache_endpoint"
	export BILLET_CACHE_TOKEN="$cache_token"
	export BILLET_BUILDKIT_CACHE_MOUNT_LIMIT_BYTES="$buildkit_cache_mount_limit_bytes"
else
	cache_endpoint=""
	cache_token=""
	buildkit_cache_mount_limit_bytes=""
fi

# BILLET IN THE GUEST AND THE HELPER THAT LAUNCHES WITH AN ENVIRONMENT FROM
# DESCRIPTOR 3. Defaulted variables, so a test executes the blocks that use them
# against fixtures.
GUEST_BILLET="${GUEST_BILLET:-/usr/libexec/billet/billet}"
# THE SAME PROGRAM BY THE NAME A JOB SEES IT UNDER, for what the job's own account
# runs (GOCACHEPROG, Bazel's credential helper, git's): the link in /opt/billet/bin,
# which the container hook mounts at that same path in a job's container, so what
# the job's configuration names is a program there too. Root never runs billet by
# this name; /opt is every account's.
JOB_BILLET="${JOB_BILLET:-/opt/billet/bin/billet}"
EXEC_ENV="${EXEC_ENV:-/usr/local/bin/billet-exec-env}"

# THE GUEST MONITOR, `billet guest monitor`, only when the node asks for it with
# the optional key guest-monitor and gave this guest a cache session to report
# over. It runs as root, from here until the runner has exited, and reports the
# guest's own view to the node, which acts on none of it. The endpoint and the
# bearer reach it as its whole environment on descriptor 3, never in an argument
# list (#352), and it is started before the registration is exported, which it
# never needs. Its output goes where this agent's does, the guest's journal and
# never the job's log. Nothing it does reaches the job's result: the agent never
# reads its status, and a monitor that does not start is a job with no report.
# The endpoint is the node's own address; the relay below is the runner's.
# BILLET_GUEST_MONITOR_START_BEGIN
guest_monitor_pid=""
if [ -n "$cache_endpoint" ] && [ -n "$cache_token" ] && [ -x "$GUEST_BILLET" ] &&
	guest_monitor=$(fetch guest-monitor 2>/dev/null) && [ "$guest_monitor" = 1 ]; then
	# A NEWLINE WOULD MAKE A SECOND VARIABLE of what follows it in the stream.
	if [[ "$cache_endpoint$cache_token" == *$'\n'* ]]; then
		log "the cache endpoint or bearer holds a newline, so the guest monitor is not started"
	else
		env -i "$EXEC_ENV" "$GUEST_BILLET" guest monitor --junit-root /home/runner/runner/_work \
			</dev/null 3<<BILLET_MONITOR_ENV &
BILLET_CACHE_ENDPOINT=$cache_endpoint
BILLET_CACHE_TOKEN=$cache_token
end
BILLET_MONITOR_ENV
		guest_monitor_pid=$!
		log "started the guest monitor"
	fi
fi
# BILLET_GUEST_MONITOR_START_END

# THE TERMINAL SERVER, where the node's metadata asks for it, which only a tier with debug.attach
# does. A UNIT OF ITS OWN AND NOT A CHILD OF THIS AGENT: a unit's children die with it, and the
# server has to outlive the runner, since a failed job's VM is held after this agent exits.
# --no-block, because nothing here waits on it and a server that does not start is a job nobody
# can attach to, which the attempt says; the job goes on.
# BILLET_GUEST_ATTACH_START_BEGIN
guest_attach_started=""
guest_attach_hold=""
guest_attach_ssh_host=""
guest_attach_ssh_port=""
guest_attach_ssh_host_key=""
if [ -x "$GUEST_BILLET" ] && guest_attach=$(fetch guest-attach 2>/dev/null) && [ "$guest_attach" = 1 ]; then
	if systemctl start --no-block billet-guest-attach.service 2>/dev/null; then
		guest_attach_started=1
		guest_attach_hold=$(fetch guest-attach-hold 2>/dev/null) || guest_attach_hold=""
		# WHERE THE JOB'S TRIGGERING USER REACHES THIS VM OVER SSH (#744), on a tier that
		# lets them; absent on every other, which prints the operator's way in alone.
		guest_attach_ssh_host=$(fetch guest-attach-ssh-host 2>/dev/null) || guest_attach_ssh_host=""
		guest_attach_ssh_port=$(fetch guest-attach-ssh-port 2>/dev/null) || guest_attach_ssh_port=""
		guest_attach_ssh_host_key=$(fetch guest-attach-ssh-host-key 2>/dev/null) || guest_attach_ssh_host_key=""
		log "started the terminal server"
	else
		log "the terminal server did not start, so this job cannot be attached to"
	fi
fi
# BILLET_GUEST_ATTACH_START_END

# BILLET_SHARED_PREPARE_BEGIN: from here to its end, and BILLET_SHARED_START,
# BILLET_CACHE_RELAY and BILLET_SHARED_ENV below, are also what the EC2 image runs at
# a job's boot. `billet ami build` extracts them from this file (scripts.GuestImageBlock,
# ec2.guestCachesLibrary), so a guest has one mechanism however it boots (ADR-024).
# Nothing in them may assume MMDS beyond `fetch`, which the EC2 image answers from
# its user data.
# THE BUILD CACHES THE TIER ENABLES, a comma-separated list the node derives from
# the tier's cache block. Absent on an older node, and meaningless without a cache
# session, so either leaves every build tool as the image ships it.
guest_caches=""
if [ -n "$cache_endpoint" ]; then
	guest_caches=$(fetch guest-caches 2>/dev/null) || guest_caches=""
fi
# BILLET_PREREAD_BEGIN
# BILLET IS READ IN AS SOON AS THE GUEST KNOWS A CACHE WILL RUN IT, in the background,
# before the job can. A fresh EC2 guest's root volume loads its blocks from the AMI's
# snapshot as they are first read, and billet's first exec there took 9.0 s, against
# 0.017 s after (c7i.2xlarge from the lane's AMI, 2026-11-13): within a second of
# Bazel's 10 s wait for its credential helper, which a job exceeded (#878). The Go,
# Bazel and Git caches each run billet as a helper.
if [ -n "$cache_endpoint" ] && [ -x "$GUEST_BILLET" ]; then
	case ",$guest_caches," in
		*,go,* | *,bazel,* | *,git,*)
			("${GUEST_PREREAD:-cat}" "$GUEST_BILLET" >/dev/null 2>&1 &)
			;;
	esac
fi
# BILLET_PREREAD_END

# TRANSPARENT ACTIONS CACHE REQUESTS USE A NODE-LOCAL TLS TERMINATOR. The proxy
# address carries this guest's cache-session identity and the CA is unique to the
# node, so both arrive through MMDS and live only on this job's ephemeral root disk.
# The bundle includes the distribution roots because SSL_CERT_FILE replaces rather
# than augments that set for clients which honour it. Interception reaches the
# runner and its containers by a DNS remap of the one results origin, not a proxy
# variable; a job-started hook copies the trust bundle into RUNNER_TEMP and
# publishes NODE_EXTRA_CA_CERTS and SSL_CERT_FILE through GITHUB_ENV. The official
# runner translates that mounted path independently for job and action containers.
#
# THE DOCKER GATEWAY IS FIXED so the value written into daemon.json before docker
# starts matches the address the listeners bind after it. It is pinned by "bip" in
# the build-time daemon.json; docker0 carries it once the daemon is up.
docker_gateway=172.17.0.1
actions_proxy=""
actions_ca_path=""
actions_hook_path=""
# THE ONE PORT A CONTAINER-DRIVER BUILDKIT CAN USE. Its own image carries its own
# trust store, which billet cannot populate, so the remapped origin presents it a
# node leaf it refuses and `type=gha` dies with x509. The cache adapter serves
# plaintext HTTP here instead and does the TLS to the node itself. Loopback only:
# the node refuses to mint a signed blob URL naming anything else, so this is
# reachable exactly by a builder given the guest's network namespace.
actions_cache_port=41321
actions_cache_url=""
# Initialized here, not only inside the interception branch: it is read
# unconditionally after Docker starts, and an untrusted job -- which gets no
# interception metadata -- would otherwise hit it unset under `set -u` and die.
container_dns_active=""
# THE NPM REGISTRY IS A SECOND INTERCEPTED ORIGIN (ADR-020), named by its own key
# so a node that does not serve it never names it, and the authority comes with
# either. Each fetch is contained: a key that is absent is the ordinary case.
#
# BILLET_INTERCEPTION_METADATA_BEGIN — the block between these markers is
# extracted and EXECUTED against a fake metadata fetch by
# TestTheAgentTakesUpEachInterceptedOriginOnlyWithItsAuthority.
npm_proxy=""
interception_named=""
if ! actions_proxy_candidate=$(fetch actions-proxy 2>/dev/null); then
	actions_proxy_candidate=""
fi
if ! npm_proxy_candidate=$(fetch npm-proxy 2>/dev/null); then
	npm_proxy_candidate=""
fi
if { [ -n "$actions_proxy_candidate" ] || [ -n "$npm_proxy_candidate" ]; } &&
	actions_ca_candidate=$(fetch actions-ca-pem 2>/dev/null) && [ -n "$actions_ca_candidate" ]; then
	interception_named=1
	actions_proxy=$actions_proxy_candidate
	npm_proxy=$npm_proxy_candidate
fi
# BILLET_INTERCEPTION_METADATA_END
if [ -n "$interception_named" ]; then
	actions_ca_dir=${BILLET_RUNNER_HOME:-/home/runner/runner}/_work/_billet
	actions_ca_path="$actions_ca_dir/actions-cache-ca.pem"
	actions_hook_path="$actions_ca_dir/actions-cache-job-started.sh"
	install -d -m 0755 -o runner -g runner "$actions_ca_dir"
	{
		cat /etc/ssl/certs/ca-certificates.crt
		printf '\n%s\n' "$actions_ca_candidate"
	} >"$actions_ca_path"
	chown runner:runner "$actions_ca_path"
	chmod 0444 "$actions_ca_path"
	cat >"$actions_hook_path" <<'ACTIONS_HOOK'
#!/bin/sh
set -eu

# NO PROXY TRAVELS THROUGH THE HOOK, only the CA and the loopback cache
# endpoint's URL. Interception is
# delivered by a DNS remap of the one results origin (see the guest agent), so
# there is no HTTPS_PROXY to publish: publishing one would route every request
# the runner and its job containers make -- action downloads, toolchains,
# artifact blob uploads -- through a single guest relay, which is exactly the
# funnel this design removed. The runner still needs the node's certificate to
# trust the intercepted origin, and job and action containers do not inherit the
# guest trust store, so the CA is copied into RUNNER_TEMP and published where the
# runner mounts it into those containers.
target="$RUNNER_TEMP/billet-actions-cache-ca.pem"
install -m 0444 "$BILLET_ACTIONS_CA_SOURCE" "$target"
# ONE BUNDLE, EVERY VARIABLE A CLIENT HONOURS. Node reads NODE_EXTRA_CA_CERTS;
# OpenSSL, Go, rustls-native-certs and curl read SSL_CERT_FILE; Python's
# requests reads certifi's bundle and IGNORES the system store unless
# REQUESTS_CA_BUNDLE says otherwise, and curl prefers CURL_CA_BUNDLE where it is
# set. The bundle carries the distribution roots too, so none of these replaces
# the trust a client had with the trust it needs.
{
	printf 'NODE_EXTRA_CA_CERTS=%s\n' "$target"
	printf 'SSL_CERT_FILE=%s\n' "$target"
	printf 'REQUESTS_CA_BUNDLE=%s\n' "$target"
	printf 'CURL_CA_BUNDLE=%s\n' "$target"
} >>"$GITHUB_ENV"

# THE ADAPTER'S URL GOES THROUGH GITHUB_ENV BECAUSE THAT IS WHERE A STEP'S
# ENVIRONMENT COMES FROM. The docker shim reads it from the environment of the
# build it fronts, and a workflow that names the adapter itself needs it inside
# `cache-to: type=gha,url_v2=...`, an expression evaluated against the env
# context; the runner's own process environment reaches neither.
# GUARDED, because this hook runs under `set -u` and the adapter is allowed to
# have failed to start: interception is not conditional on it.
if [ -n "${BILLET_ACTIONS_CACHE_URL:-}" ]; then
	printf 'BILLET_ACTIONS_CACHE_URL=%s\n' "$BILLET_ACTIONS_CACHE_URL" >>"$GITHUB_ENV"
fi

# THE SHIM'S DIRECTORY GOES FIRST ON EVERY STEP'S PATH, on the host and inside a
# job container (where the container hook has bind-mounted it), so a build run
# by whatever docker client an image carries is fronted by the shim.
# GUARDED like the URL above: the runner sets GITHUB_PATH for a job hook, and a
# harness that runs this script without one must not turn that into a failure.
if [ -n "${GITHUB_PATH:-}" ]; then
	printf '%s\n' /opt/billet/bin >>"$GITHUB_PATH"
fi

# THE RUNNER RUNS ONE JOB-STARTED HOOK, and this is it where interception is on. An
# image with a hook of its own (the EC2 image's job timing) names it here, and a
# failure of that one is its own business.
if [ -n "${BILLET_JOB_STARTED_NEXT:-}" ]; then
	"$BILLET_JOB_STARTED_NEXT" || true
fi
ACTIONS_HOOK
	chown runner:runner "$actions_hook_path"
	chmod 0555 "$actions_hook_path"

	# THE NODE CA JOINS THE GUEST SYSTEM TRUST STORE, not only the runner's env.
	# The DNS remap captures EVERY process in the guest, including dockerd and the
	# BuildKit it embeds, which resolve the results origin through /etc/hosts and
	# trust only the system store. Without the CA there they would fail the TLS
	# handshake against the node's leaf where before they went direct to GitHub --
	# so `type=gha` cache export/import would break rather than pass through. The
	# runner's own SSL_CERT_FILE and the container hook stay as they are; this adds
	# the daemon-side clients the proxy variable used to leave untouched. (A buildx
	# `docker-container` builder runs BuildKit in its own image with its own store
	# and is not reached by this at all -- that builder is served by the plaintext
	# loopback adapter below, which it must be pointed at explicitly; see
	# docs/operating/actions-cache.md.)
	# Best effort, and deliberately NOT a gate on interception. The runner and the
	# job/action containers trust the node leaf through their own NODE_EXTRA_CA_CERTS
	# bundle, so their cache and artifact traffic is unaffected if this fails. The
	# only clients that depend on the system store are daemon-side ones reaching the
	# remapped origin -- BuildKit's type=gha -- which is already the measured
	# limitation the conformance buildkit-gha lane covers; a failure here degrades
	# that one path to it rather than the whole cache, so it must not disable the remap.
	install -d -m 0755 /usr/local/share/ca-certificates
	if printf '%s\n' "$actions_ca_candidate" \
		>/usr/local/share/ca-certificates/billet-actions-cache.crt &&
		update-ca-certificates >/dev/null 2>&1; then
		:
	else
		log "the node CA could not be added to the system trust store; daemon-side type=gha builds fall to the measured limitation, runner and container caches are unaffected"
	fi

	# CONTAINER DNS IS POINTED AT THE GUEST RESOLVER BEFORE DOCKER STARTS. dockerd
	# reads daemon.json only at start and does not reload "dns" on SIGHUP, so this
	# has to land now -- the same window the registry-mirror merge above uses --
	# not after the daemon is running. The gateway is pinned by "bip", so its
	# address is known here even though docker0 does not exist yet.
	#
	# THE LIST IS FAIL-SAFE ONLY IF IT HAS A REAL UPSTREAM to fall through to, so
	# it is built ONLY when at least one non-stub upstream is found: [gateway,
	# ...upstreams]. If the guest resolver is later down, a container's query is
	# refused on the gateway and falls through to those upstreams unchanged -- a
	# missed cache remap, never broken container DNS. With no real upstream the
	# merge is skipped entirely and containers keep resolving through the host's
	# own resolver as before, rather than being pinned to a resolver-only-of-one.
	# Every step is guarded because this runs under `set -e`: a malformed resolver
	# file must degrade the cache, never abort the agent before the runner starts.
	# billet-dns-upstreams validates and orders the list ([gateway, ...upstreams]),
	# emitting nothing when no real upstream survives -- the one place a value dockerd
	# would reject is kept out of daemon.json. Its filtering is behavior-tested; the
	# guard here just refuses to touch daemon.json unless it produced a usable list.
	#
	# FOR THE NPM CACHE TOO, which remaps nothing for a container (ADR-020: a
	# container does not trust the node's authority) and needs the resolver for the
	# opposite reason. Without "dns" here, a container on a user-defined network
	# asks Docker's embedded resolver, which asks the guest's systemd-resolved,
	# which reads /etc/hosts: it was answered 127.0.2.1, its own loopback, and npm
	# in it failed ECONNREFUSED (measured in a guest, Docker 28.0.4, 2026-10-23).
	# The guest resolver below never reads /etc/hosts, so the container reaches the
	# registry directly; it also stops answering a job's own /etc/hosts entries to
	# such a container, as it already does where the Actions cache is on.
	docker_daemon_json=/etc/docker/daemon.json
	docker_daemon_staged=/run/billet-docker-daemon.json
	dns_upstreams=/usr/local/bin/billet-dns-upstreams
	# BILLET_CONTAINER_DNS_CONFIG_BEGIN — the block between these markers is
	# extracted and EXECUTED against a scratch daemon.json and a fake upstream
	# lister by TestTheContainerResolverIsConfiguredForEitherRemappedOrigin.
	upstream_resolv=/run/systemd/resolve/resolv.conf
	if [ ! -s "$upstream_resolv" ]; then
		upstream_resolv=/etc/resolv.conf
	fi
	if { [ -n "$actions_proxy" ] || [ -n "$npm_proxy" ]; } &&
		dns_json=$("$dns_upstreams" "$docker_gateway" "$upstream_resolv" 2>/dev/null) &&
		[ -n "$dns_json" ]; then
		# Merge ONLY onto the existing config read successfully -- replacing an
		# unreadable daemon.json with {} would discard the baked-in storage-driver,
		# containerd-snapshotter and bip. On a read failure, leave it untouched and do
		# not activate the container remap. (cat in the `if` keeps set -e from exiting.)
		if daemon_base=$(cat "$docker_daemon_json" 2>/dev/null) && [ -n "$daemon_base" ] &&
			rendered=$(jq -c --argjson dns "$dns_json" \
				'if type == "object" then . + {"dns": $dns} else error("not an object") end' \
				<<<"$daemon_base" 2>/dev/null) &&
			printf '%s\n' "$rendered" >"$docker_daemon_staged" &&
			install -m 0644 "$docker_daemon_staged" "$docker_daemon_json"; then
			container_dns_active=1
		fi
	fi
	if [ -z "$container_dns_active" ] && [ -n "$actions_proxy" ]; then
		log "container cache DNS was not configured; containers will use GitHub's cache directly"
	fi
	# BILLET_CONTAINER_DNS_CONFIG_END
fi
# BILLET_SHARED_PREPARE_END

# Docker is deliberately not enabled at boot. Starting it only after the cache
# device is mounted is what makes /var/lib/docker transparent to service
# containers rather than a volume that hides a daemon's already-open files.
if ! /usr/local/bin/billet-docker-cache prepare; then
	exit 1
fi

# INTERCEPTION IS DELIVERED BY A DNS REMAP OF ONE HOST, not a catch-all proxy.
# The results origin resolves to a guest-local transparent passthrough that
# tunnels to the node; every other destination resolves normally and goes direct.
# That routing is the whole point: an HTTPS_PROXY funnels ALL of the runner's
# traffic through one guest relay, and bulk transfers -- action tarballs,
# toolchains, artifact blob uploads -- stall and corrupt through it while small
# cache calls survive. The node still terminates TLS and decides handle-or-splice
# per request, so nothing about the interception itself changes here.
#
# THE FORWARDER BINDS THE DOCKER GATEWAY so the runner and job/service containers
# reach it at one address. The runner is remapped through /etc/hosts; containers
# do not inherit /etc/hosts, so a guest dnsmasq bound to the same gateway answers
# their queries and dockerd is pointed at it. Everything dnsmasq does not remap it
# forwards to the real upstream, so container egress is unaffected.
# THE SYSTEM INTERPRETER, NEVER ONE FROM THE TOOLCACHE, for every passthrough. A
# job may free disk by deleting $AGENT_TOOLSDIRECTORY, as the guest-image build
# itself does and as the common disk-reclaiming actions do; with the passthrough
# running from a toolcache Python, its next restart or lazy import failed, the
# remapped origin refused every connection, and the job's artifact upload failed
# with ECONNREFUSED after a two-hour build (2026-10-04).
# BILLET_SHARED_START_BEGIN
python_runtime=""
if [ -x /usr/bin/python3 ]; then
	python_runtime=/usr/bin/python3
fi
actions_cache_active=""
if [ -n "$actions_proxy" ] && [ -n "$actions_ca_path" ] && [ -n "$actions_hook_path" ]; then
	# These probes run under `set -o pipefail`, so a missing toolcache directory or a
	# docker0 that is not up would otherwise fail the pipeline and EXIT the agent.
	# `if ! x=$(...); then x=""` contains that AND guarantees the variable is empty on
	# failure, so the guard below skips interception -- a job on GitHub's cache
	# directly, never a dead job.
	# docker0 must carry the pinned gateway, or the listeners would bind an address
	# daemon.json's dns list does not name and containers could not reach them.
	if ! docker_bridge=$(ip -4 -o addr show docker0 2>/dev/null |
		awk 'NR == 1 {split($4, a, "/"); print a[1]}'); then
		docker_bridge=""
	fi
	# Resolve the REAL results origin NOW, while its name still resolves to GitHub --
	# the /etc/hosts remap below repoints it at this listener. These addresses are
	# the passthrough's fail-open path: if the node cannot take a tunnel, the
	# client's TLS is relayed straight to GitHub so its cache call misses but the
	# artifact, log-archive and step traffic sharing this origin keeps working. The
	# gateway is excluded so a pre-existing remap cannot make the fallback a loop.
	#
	# A NON-EMPTY FALLBACK IS REQUIRED to activate: without it a later node outage
	# has nowhere to fail open to and the passthrough would close mid-TLS clients,
	# failing the artifact and log traffic that shares this origin. If resolution
	# yields nothing, interception is not activated and every origin stays direct.
	if ! results_fallback=$(getent ahostsv4 results-receiver.actions.githubusercontent.com 2>/dev/null |
		awk -v gateway="$docker_gateway" '$1 != gateway {print $1}' | sort -u | paste -sd, -); then
		results_fallback=""
	fi
	# SYSTEMD OWNS THE LISTENING SOCKET, via a transient .socket unit paired with the
	# service. PID 1 binds the privileged :443 before dropping the service to runner,
	# so the process needs no CAP_NET_BIND_SERVICE; and the socket outlives a service
	# crash -- new connections queue in its backlog during the ~100ms restart instead
	# of being refused, which is the gap a bare Restart=always leaves. Type=notify
	# makes the unit "active" only once the python has adopted the socket and reached
	# its accept loop, so the readiness gate below means "serving", not "forked".
	if [ -n "$python_runtime" ] && [ "$docker_bridge" = "$docker_gateway" ] && [ -n "$results_fallback" ] &&
		systemd-run --quiet --unit=billet-actions-proxy --collect --uid=runner --gid=runner \
			--property=Type=notify --property=NotifyAccess=main --property=TimeoutStartSec=5s \
			--property=Restart=always --property=RestartSec=100ms \
			--socket-property=ListenStream="$docker_gateway:443" \
			--socket-property=Accept=no --socket-property=FlushPending=no \
			"$python_runtime" /usr/local/bin/billet-actions-proxy \
			--systemd-socket --upstream "$actions_proxy" \
			--fallback-addr "$results_fallback"; then
		# systemd-run started only the SOCKET; the service is activated on demand. The
		# socket accepts a connection before -- or without -- the service adopting the
		# descriptor, so a bare TCP probe would mark interception active over a not-yet
		# -serving (or crash-looping) service and remap DNS at a dead backend. Start the
		# service explicitly instead: with Type=notify, `systemctl start` blocks until
		# the process sent READY=1 (it adopted the socket and reached its accept loop)
		# or TimeoutStartSec elapsed, so its exit status IS the readiness signal.
		if systemctl start billet-actions-proxy.service 2>/dev/null; then
			actions_cache_active=1
		fi
	fi
	if [ -z "$actions_cache_active" ]; then
		log "the Actions cache passthrough did not start (or the origin did not resolve); this job will use GitHub's cache directly"
		systemctl stop billet-actions-proxy.socket billet-actions-proxy.service 2>/dev/null || true
	fi

	# THE PLAINTEXT ADAPTER, for the one client the DNS remap cannot reach. Same
	# script, same tunnel, same fail-open addresses; the difference is that this
	# one terminates nothing and TERMINATES the TLS itself, so BuildKit never
	# meets a certificate it has to trust. It is a SEPARATE unit rather than a
	# second listener in the passthrough, so a crash of one is not a crash of both
	# and the passthrough's socket-activation contract is untouched.
	#
	# BOUND ON THE DOCKER GATEWAY, NOT LOOPBACK. A builder made with buildx's
	# docker-container driver lives in its own network namespace, where loopback
	# is its own and the guest's is out of reach without `network=host`; the
	# gateway is the one address both the guest and every container on the
	# bridge can dial. It is still inside the guest: nothing outside the microVM
	# routes to it, the node mints blob URLs naming it only for the adapter, and
	# the job's containers are the job's own. The `docker` shim on the job's PATH
	# points a build here, so no workflow has to.
	#
	# NOT A GATE ON INTERCEPTION, and what that costs is worth stating exactly. If
	# it does not start, the shim has nothing to point at and a container-driver
	# build fails its `type=gha` step with the same x509 it would have hit without
	# billet -- buildx fills an empty url_v2 from the real results URL, which is
	# DNS-remapped to a certificate the builder cannot verify. Everything else is
	# untouched: the runner's own cache, the artifacts and the logs all keep going
	# through the passthrough. Taking the remap down with it would trade a working
	# cache for a path that fails either way.
	#
	# BILLET_ADAPTER_START_BEGIN — the block between these markers is extracted and
	# EXECUTED against fake service-manager commands by
	# TestTheAgentPublishesTheAdapterURLOnlyWhenItIsServing. Grepping the agent for
	# a unit name proves only that the text is present, which the shutdown line
	# below satisfies on its own.
	if [ -n "$actions_cache_active" ]; then
		if [ -n "$python_runtime" ] &&
			systemd-run --quiet --unit=billet-actions-cache-adapter --collect \
				--uid=runner --gid=runner \
				--property=Type=notify --property=NotifyAccess=main \
				--property=TimeoutStartSec=5s \
				--property=Restart=always --property=RestartSec=100ms \
				--socket-property=ListenStream="$docker_gateway:$actions_cache_port" \
				--socket-property=Accept=no --socket-property=FlushPending=no \
				"$python_runtime" /usr/local/bin/billet-actions-proxy \
				--mode cache-adapter --systemd-socket --upstream "$actions_proxy" \
				--fallback-addr "$results_fallback" --ca-file "$actions_ca_path" &&
			systemctl start billet-actions-cache-adapter.service 2>/dev/null; then
			actions_cache_url="http://$docker_gateway:$actions_cache_port/"
		else
			log "the BuildKit cache adapter did not start; a container-driver build will fail"
			log "its type=gha step exactly as it does without billet, and nothing else is affected"
			systemctl stop billet-actions-cache-adapter.socket \
				billet-actions-cache-adapter.service 2>/dev/null || true
		fi
	fi
	# BILLET_ADAPTER_START_END
fi

# THE RUNNER RESOLVES THE RESULTS ORIGIN THROUGH /etc/hosts, and only that one
# name. Every other host is untouched, so the runner's action, toolchain and
# artifact-blob traffic resolves normally and never reaches the passthrough.
if [ -n "$actions_cache_active" ]; then
	printf '%s results-receiver.actions.githubusercontent.com\n' "$docker_gateway" >>/etc/hosts
fi

# THE NPM REGISTRY IS REMAPPED FOR THE GUEST'S OWN PROCESSES ONLY (ADR-020). Its
# passthrough listens on a loopback address, which no container on the bridge can
# reach, and only /etc/hosts names it: a container does not trust the node's
# authority and would fail its handshake rather than miss, so containers resolve
# the registry through their own resolver, which never reads this file
# (`--no-hosts` below), and go direct. The fallback addresses are the registry's
# own, resolved before the remap, so a node that cannot take the tunnel leaves
# npm reaching the registry, exactly as without the cache.
#
# A CONTAINER ON THE GUEST'S OWN NETWORK STILL MEETS IT: Docker copies the guest's
# /etc/hosts into a --network host container, which then reaches this listener
# and refused the node's certificate (measured in a guest, 2026-10-23). So the
# passthrough tunnels only the guest's own processes (--guest-processes-only) and
# relays every other connection to the registry's own addresses.
guest_hosts_file=/etc/hosts
# BILLET_NPM_START_BEGIN — the block between these markers is extracted and
# EXECUTED against fake service-manager commands by
# TestTheAgentRemapsTheNpmRegistryOnlyWhenItsPassthroughServes.
npm_cache_active=""
npm_loopback=127.0.2.1
# ONLY WITH THE CONTAINER RESOLVER IN PLACE: without it a container on a
# user-defined network resolves the registry through the guest's /etc/hosts to
# its own loopback and fails, where without the cache it reached the registry.
if [ -n "$npm_proxy" ] && [ -n "$actions_ca_path" ] && [ -z "$container_dns_active" ]; then
	log "container DNS was not configured; npm will reach the registry directly"
fi
if [ -n "$npm_proxy" ] && [ -n "$actions_ca_path" ] && [ -n "$container_dns_active" ]; then
	if ! npm_fallback=$(getent ahostsv4 registry.npmjs.org 2>/dev/null |
		awk '$1 !~ /^127\./ {print $1}' | sort -u | paste -sd, -); then
		npm_fallback=""
	fi
	if [ -n "$python_runtime" ] && [ -n "$npm_fallback" ] &&
		systemd-run --quiet --unit=billet-npm-proxy --collect --uid=runner --gid=runner \
			--property=Type=notify --property=NotifyAccess=main --property=TimeoutStartSec=5s \
			--property=Restart=always --property=RestartSec=100ms \
			--socket-property=ListenStream="$npm_loopback:443" \
			--socket-property=Accept=no --socket-property=FlushPending=no \
			"$python_runtime" /usr/local/bin/billet-actions-proxy \
			--systemd-socket --upstream "$npm_proxy" --origin registry.npmjs.org \
			--fallback-addr "$npm_fallback" --guest-processes-only &&
		systemctl start billet-npm-proxy.service 2>/dev/null; then
		npm_cache_active=1
	else
		log "the npm cache passthrough did not start (or the registry did not resolve); npm will reach the registry directly"
		systemctl stop billet-npm-proxy.socket billet-npm-proxy.service 2>/dev/null || true
	fi
fi
if [ -n "$npm_cache_active" ]; then
	printf '%s registry.npmjs.org\n' "$npm_loopback" >>"$guest_hosts_file"
fi
# BILLET_NPM_START_END

# CONTAINERS DO NOT INHERIT /etc/hosts, so a guest dnsmasq answers for them at the
# gateway dockerd's dns list already names. It ALWAYS forwards; it adds the results
# remap ONLY when the passthrough is up, so if the passthrough never started a
# container resolves the origin to real GitHub and goes direct (a miss) rather than
# to a dead listener. It runs whenever container DNS was configured -- which happens
# only when a real upstream was found -- so a resolver outage falls through to those
# upstreams rather than breaking container DNS.
#
# BILLET_CONTAINER_DNS_BEGIN — the block between these markers is extracted and
# EXECUTED against a fake service manager by
# TestTheContainerResolverNeverAnswersFromTheGuestsHostsFile.
if [ -n "$container_dns_active" ]; then
	upstream_resolv=/run/systemd/resolve/resolv.conf
	if [ ! -s "$upstream_resolv" ]; then
		upstream_resolv=/etc/resolv.conf
	fi
	# --resolv-file names the upstreams dnsmasq forwards to; do NOT also pass
	# --no-resolv, which would win and leave it with none, failing every query it
	# does not remap. --conf-file=/dev/null keeps it to these arguments alone, and
	# -u root avoids dropping to a dnsmasq user that dnsmasq-base does not create.
	# --no-hosts: dnsmasq answers from /etc/hosts unless told not to, and that file
	# names the npm registry's loopback passthrough, which a container can neither
	# reach nor trust. The Actions remap is its one explicit --address instead.
	dnsmasq_args=(--keep-in-foreground --no-daemon --conf-file=/dev/null -u root --no-hosts
		--listen-address="$docker_gateway" --bind-interfaces
		--resolv-file="$upstream_resolv")
	if [ -n "$actions_cache_active" ]; then
		dnsmasq_args+=(--address="/results-receiver.actions.githubusercontent.com/$docker_gateway")
	fi
	if ! systemd-run --quiet --unit=billet-cache-dns --collect \
		--property=Restart=always --property=RestartSec=100ms \
		/usr/sbin/dnsmasq "${dnsmasq_args[@]}"; then
		log "the container cache resolver did not start; containers will use GitHub's cache directly"
	fi
fi
# BILLET_CONTAINER_DNS_END
# BILLET_SHARED_START_END

# THE COMMAND ARRIVES AS JSON IN A STRING, and both halves of that are deliberate.
#
# JSON, because a tier's command is an argv, and word-splitting it here would be
# billet guessing at somebody's quoting.
#
# In a STRING, because the metadata service cannot hand over anything else. A plain
# GET is answered in IMDS format, which renders a JSON string or lists the keys of a
# JSON object — and nothing else. An array comes back 501, "Cannot retrieve value. The
# value has an unsupported type." billet sent one as a real array once: the guest
# reached this exact line, got the 501, and stopped. Everything before it had worked,
# so what an operator saw was a microVM that booted perfectly and ran no job.
#
# `Accept: application/json` would fetch an array correctly today, and is deliberately
# NOT used: setting `imds_compat` on the service makes firecracker ignore that header,
# which would make this a guest that stops working because of a change on the host.
cmd=()

if ! raw=$(fetch command); then
	log "no command in the metadata; billet may be sending it in a form the service "
	log "cannot serve — only strings and objects can be fetched in IMDS format"
	exit 1
fi

# ONE BASE64 LINE PER ARGUMENT, so an argument may contain anything an argument is
# allowed to contain. Reading `jq -r '.[]'` directly is newline-delimited, which
# silently splits an argument containing a newline into two — billet quietly editing
# somebody's argv, which is the exact thing carrying this as JSON exists to prevent.
# Measured: `["/bin/sh","-c","echo one\ntwo","tail arg"]` came back as five arguments.
#
# BILLET_AGENT_DECODE_BEGIN — the block between these markers is extracted verbatim
# and exercised by TestTheGuestAgentReconstructsAnArgvExactly. Reading `raw` and
# leaving `cmd` is the whole contract; keep it that way or the test will say so.

# AND JQ'S STATUS IS CHECKED BEFORE ANYTHING IS BUILT FROM ITS OUTPUT, because a
# `while read` fed by process substitution cannot see it — neither `set -e` nor
# `pipefail` reaches across that redirect. A jq that emitted three arguments and then
# failed would hand the runner a TRUNCATED argv, which is worse than no argv at all:
# `sh -c 'rm -rf x' extra` and `sh -c 'rm -rf x'` are different commands and only one
# of them was asked for.
#
# --slurp SO THAT "ONE ARGV" MEANS ONE. Without it jq reads a STREAM of documents and
# `-e` reports only the last one's result, so `["/bin/printf","%s"] ["extra"]` passed
# validation, encoded the records of BOTH, and produced a command nobody sent.
#
# AND NO ARGUMENT MAY CONTAIN A NUL, because a command substitution cannot hold one:
# bash drops it, so an argument carrying one would arrive SHORTER than it was sent --
# changed silently, which is the one outcome this whole path exists to prevent. billet
# refuses these before sending; the guest refuses them again because the argv it runs
# should depend on what it can actually carry, not on the sender being careful.
#
# THIS CATCHES THE JSON ESCAPE AND NOT A LITERAL NUL BYTE, and that limit is deliberate
# rather than overlooked. `raw` was read with a command substitution too, so bash has
# already dropped any literal NUL before this line runs; catching those would mean
# never letting the metadata touch a shell variable at all, which is a different agent.
#
# It is not worth being a different agent. A literal NUL can only arrive if something
# other than billet is writing this microVM's metadata, and whatever can do that can
# simply write `["/bin/whatever"]` instead — the NUL wins it nothing it did not already
# have. So this refuses what a WRONG billet could send, which is the threat that is
# real, and does not pretend to defend against a REPLACED one, which it cannot.
if ! printf '%s' "$raw" | jq -e --slurp '
	length == 1 and (.[0] | type == "array" and length > 0
		and all(.[]; type == "string" and (contains("\u0000") | not)))' >/dev/null; then
	log "the command in the metadata is not a single non-empty array of NUL-free strings"
	exit 1
fi

# EVERY RECORD CARRIES A BYTE IN FRONT, SO NO RECORD IS EVER AN EMPTY LINE.
#
# `$()` strips ALL trailing newlines, and an EMPTY argument encodes to an empty line —
# so a command whose last argument was empty simply lost it, and `sh -c '…' arg ''`
# reached the guest as `sh -c '…' arg`. That is a different command: `$#` is 1 instead
# of 2, and a script that tests its argument count takes a different branch. A constant
# byte in front means the final record always has content for `$()` to keep.
if ! encoded=$(printf '%s' "$raw" | jq -r --slurp '.[0][] | @base64 | "x" + .'); then
	log "the command in the metadata could not be encoded for transfer"
	exit 1
fi

while IFS= read -r line; do
	# THE SENTINEL EXISTS BECAUSE $() STRIPS TRAILING NEWLINES and an argument is
	# allowed to end in one. Append a byte inside the substitution and take it off
	# outside — and do both in ONE step, because a decode helper that RETURNED the
	# value would have it stripped a second time by the substitution that called it.
	#
	# `&&` RATHER THAN `;`, so the status is base64's. With a `;` the substitution
	# reports the status of the final `printf`, which is always 0 — so a decoder that
	# failed would contribute an empty argument and `set -e` would never see it.
	if ! decoded=$(printf '%s' "${line#x}" | base64 -d && printf X); then
		log "an argument in the command could not be decoded"
		exit 1
	fi

	cmd+=("${decoded%X}")
done <<<"$encoded"

# AND THE COUNT IS PROVED RATHER THAN ASSUMED.
#
# Every framing bug this decode has had was a silent one: an argument split in two, an
# argument dropped, a truncated argv from a failure nothing observed. Each of them
# changes the NUMBER of arguments, and the number is something the metadata states
# independently — so comparing them turns the whole class into a loud failure at the
# one moment somebody can still act on it.
want=$(printf '%s' "$raw" | jq --slurp '.[0] | length')

# AND `want` IS PROVED TO BE A NUMBER FIRST. `[ x -ne y ]` on a non-number is an
# ERROR, not a false -- and an error inside an `if` condition is simply a branch not
# taken, so the guard would wave through exactly the input it was added to catch.
case "$want" in
	'' | *[!0-9]*)
		log "the command in the metadata does not have a countable number of arguments"
		exit 1
		;;
esac

if [ "${#cmd[@]}" -ne "$want" ]; then
	log "the command has $want arguments and ${#cmd[@]} came back; refusing to run a"
	log "command that is not the one billet sent"
	exit 1
fi

# BILLET_AGENT_DECODE_END

if [ "${#cmd[@]}" -eq 0 ]; then
	log "the command in the metadata is empty"
	exit 1
fi

log "starting $name with ${#cmd[@]} argument(s)"

export ACTIONS_RUNNER_INPUT_JITCONFIG="$jit"

cd /home/runner/runner
# THE BUILD CACHES REACH THE NODE THROUGH A RELAY THAT WAITS OUT A NODE RESTART
# (#374). A node handing over leaves this guest running while its cache listener
# is gone until the next process starts, and a `git fetch` sent to the node's own
# address in that gap is refused and fails the job: nothing in Git falls back.
# The relay listens on the docker gateway, where the job and its containers can
# both reach it, and splices each connection to the node, redialling while the
# node is away. Everything that names the cache after this point (the runner's
# BILLET_CACHE_ENDPOINT, the git rewrite and its credential helper, bazelrc, the
# Go helper) names the relay. The Docker image store was attached above, before
# Docker, and keeps the node's own address. An https endpoint (an EC2 guest's) goes
# through it too: the relay then does the TLS to the node itself, and every client
# speaks plain HTTP on the guest's own bridge. An endpoint whose relay does not start
# is left direct.
# BILLET_CACHE_RELAY_BEGIN
cache_relay_port=41322
if [ -n "$cache_endpoint" ]; then
	if ! relay_bridge=$(ip -4 -o addr show docker0 2>/dev/null |
		awk 'NR == 1 {split($4, a, "/"); print a[1]}'); then
		relay_bridge=""
	fi
	if [ -x /usr/bin/python3 ] && [ "$relay_bridge" = "$docker_gateway" ] &&
		systemd-run --quiet --unit=billet-cache-relay --collect --uid=runner --gid=runner \
			--property=Type=notify --property=NotifyAccess=main --property=TimeoutStartSec=5s \
			--property=Restart=always --property=RestartSec=100ms \
			--socket-property=ListenStream="$docker_gateway:$cache_relay_port" \
			--socket-property=Accept=no --socket-property=FlushPending=no \
			/usr/bin/python3 /usr/local/bin/billet-actions-proxy \
			--mode node-relay --systemd-socket --upstream "${cache_endpoint%/}" &&
		systemctl start billet-cache-relay.service 2>/dev/null; then
		cache_endpoint="http://$docker_gateway:$cache_relay_port"
	else
		log "the cache relay did not start; the build caches name the node directly and a node restart during this job fails a git fetch that lands in it"
		systemctl stop billet-cache-relay.socket billet-cache-relay.service 2>/dev/null || true
	fi
fi
# BILLET_CACHE_RELAY_END

# RUNNER_TOOL_CACHE IS PASSED THROUGH THE exec, not left to the environment.
#
# /etc/environment is read by PAM for login sessions and does NOT apply to systemd
# services, and this agent IS one -- so setting it there alone would leave every
# job looking in the runner's default _work/_tool, finding nothing, and downloading
# a runtime the image already contains. Nothing would report that: the job would
# simply be slower.
#
# setpriv does not create a login environment either. HOME, USER and LOGNAME are
# part of the runner-account contract, not conveniences: actions/setup-go can
# install a toolchain without them and then Go refuses to start because it has no
# user cache directory. The EC2 image entrypoint establishes the same three values.
runner_env=(
	"ACTIONS_RUNNER_INPUT_JITCONFIG=$ACTIONS_RUNNER_INPUT_JITCONFIG"
	"ACTIONS_RUNNER_RETURN_JOB_RESULT_FOR_HOSTED=true"
	"ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE=${ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE:-}"
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	"HOME=/home/runner"
	"USER=runner"
	"LOGNAME=runner"
	# A UTF-8 LOCALE, as GitHub's Ubuntu runners export: without one the job runs in
	# C, and tools that normalise or print Unicode fail or mangle it.
	"LANG=C.UTF-8"
	"RUNNER_TOOL_CACHE=/opt/hostedtoolcache"
	"AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache"
)

# WHAT THE IMAGE SAYS IT IS, added to what the job will see.
#
# THIS ARRAY IS THE JOB'S WHOLE ENVIRONMENT -- the launch starts from `env -i`, so
# a variable absent here does not exist for the job whatever /etc/environment says.
# The build writes /etc/billet-image-env with the values a hosted runner exports
# (ImageOS and friends), and they have to be read in HERE to reach a job at all.
#
# READ AS DATA, NOT SOURCED. `source` on a file would execute it, and while this
# one is written by the build, a shell that executes a config file is a shape
# worth not having. Only lines whose name is a variable's are taken, and any other
# line is skipped rather than ending the launch: an image that lost this file
# should run jobs that download their own toolchains, not refuse to run jobs at
# all, and billet-exec-env refuses a name that is not a variable's.
# THE PATH IS A DEFAULTED VARIABLE so a test can drive this exact code against a
# fixture. Grepping the agent for the assignment proves only that the text is
# present, which is satisfied by dead code -- the seam is what lets the block be
# EXECUTED and its effect on the array observed.
IMAGE_ENV_FILE="${IMAGE_ENV_FILE:-/etc/billet-image-env}"

if [ -r "$IMAGE_ENV_FILE" ]; then
	while IFS= read -r line; do
		if [[ "$line" =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] && [[ "$line" != OPTIND=* ]]; then
			runner_env+=("$line")
		fi
	done <"$IMAGE_ENV_FILE"
fi
# BILLET_SHARED_ENV_BEGIN
# BILLET_CACHE_ENV_BEGIN
if [ -n "$cache_endpoint" ] && [ -n "$cache_token" ]; then
	runner_env+=("BILLET_CACHE_ENDPOINT=$cache_endpoint" "BILLET_CACHE_TOKEN=$cache_token"
		"BILLET_BUILDKIT_CACHE_MOUNT_LIMIT_BYTES=$buildkit_cache_mount_limit_bytes")
fi
# BILLET_CACHE_ENV_END
# THE BUILD CACHES, each configured only when the node offered it AND this image
# carries billet to serve it; an image without the binary builds cold rather than
# naming a GOCACHEPROG the go command cannot start, which fails every build. The
# seams are defaulted variables so a test executes this block against fixtures.
BAZELRC_FILE="${BAZELRC_FILE:-/etc/bazel.bazelrc}"
GITCONFIG_FILE="${GITCONFIG_FILE:-/etc/gitconfig}"
# BILLET_GUEST_CACHES_BEGIN
guest_go=""
guest_go_tests=""
guest_bazel=""
guest_git=""
if [ -n "$cache_endpoint" ] && [ -n "$cache_token" ] && [ -x "$GUEST_BILLET" ]; then
	IFS=, read -r -a requested_caches <<<"$guest_caches"
	for cache in ${requested_caches[@]+"${requested_caches[@]}"}; do
		case "$cache" in
			go) guest_go=1 ;;
			go-test-results) guest_go_tests=1 ;;
			bazel) guest_bazel=1 ;;
			git) guest_git=1 ;;
			*) log "this image does not know the guest cache \"$cache\"; ignoring it" ;;
		esac
	done
fi
if [ -n "$guest_go" ]; then
	# THE ONLY WAY OUT IS GOCACHEPROG= (EMPTY) IN A WORKFLOW: the go command
	# prefers GOCACHEPROG to GOCACHE, so setting GOCACHE alone changes nothing.
	runner_env+=("GOCACHEPROG=$JOB_BILLET cache gocacheprog")
	# TEST RESULTS ARE SHARED ONLY WHEN THE TIER SAYS SO. Without it every go
	# test runs; GOFLAGS applies -count=1 to the commands that know it and no
	# other.
	if [ -z "$guest_go_tests" ]; then
		runner_env+=("GOFLAGS=-count=1")
	fi
fi
if [ -n "$guest_bazel" ]; then
	# THE BEARER IS NOT IN THIS FILE. Bazel asks the credential helper, which
	# answers from the runner's environment and only for the node's own host.
	bazel_host=${cache_endpoint#*://}
	bazel_host=${bazel_host%%/*}
	bazel_host=${bazel_host%%:*}
	{
		printf '%s\n' "build --remote_cache=${cache_endpoint%/}/v1/cas/bazel"
		printf '%s\n' "build --credential_helper=$bazel_host=${JOB_BILLET%/*}/bazel-credential-helper"
	} >>"$BAZELRC_FILE"
fi
if [ -n "$guest_git" ]; then
	# FETCHES FROM github.com GO THROUGH THE NODE; PUSHES DO NOT. The rewrite
	# drops the header actions/checkout scopes to github.com, so the credential
	# helper hands it back to the node, which asks GitHub before serving a byte.
	# Only https://github.com/ is rewritten: SSH and every other host are
	# untouched. git hands the helper the repository's path, so a user's own
	# credential is asked for that repository, as git would ask it of github.com.
	git_origin=${cache_endpoint%/}
	{
		printf '%s\n' "[url \"$git_origin/v1/git/github.com/\"]"
		printf '\t%s\n' "insteadOf = https://github.com/"
		printf '%s\n' '[url "https://github.com/"]'
		printf '\t%s\n' "pushInsteadOf = https://github.com/"
		printf '%s\n' "[credential \"$git_origin\"]"
		printf '\t%s\n' "helper = $JOB_BILLET cache git-credential"
		printf '\t%s\n' "useHttpPath = true"
	} >>"$GITCONFIG_FILE"
fi
# BILLET_GUEST_CACHES_END
if [ -n "$actions_cache_active" ] && [ -n "$actions_ca_path" ] && [ -n "$actions_hook_path" ]; then
	# NO HTTPS_PROXY. Interception reaches the runner by a DNS remap of the one
	# results origin, so only that host's traffic is redirected and every other
	# request -- action downloads, toolchains, artifact blob uploads -- resolves
	# normally and goes direct. The runner still needs the node's CA to trust the
	# intercepted origin, and the job-started hook publishes it into containers.
	runner_env+=("NODE_EXTRA_CA_CERTS=$actions_ca_path" "SSL_CERT_FILE=$actions_ca_path"
		"BILLET_ACTIONS_CA_SOURCE=$actions_ca_path"
		"ACTIONS_RUNNER_HOOK_JOB_STARTED=$actions_hook_path")
	# THE DOCKER SHIM GOES INTO JOB CONTAINERS ONLY WHERE INTERCEPTION IS: a tier
	# without it has nothing for the shim to point at.
	runner_env+=("BILLET_CONTAINER_SHIM=1")
	# ONLY WHEN THE ADAPTER IS ACTUALLY SERVING. The docker shim, and a workflow
	# that writes `url_v2=${{ env.BILLET_ACTIONS_CACHE_URL }}`, point BuildKit
	# wherever this says, so publishing it for a listener that never started
	# would point a build at a refused connection instead of leaving it on
	# GitHub's cache.
	#
	# BILLET_ADAPTER_ENV_BEGIN — extracted and executed with the startup block
	# above by TestTheAgentPublishesTheAdapterURLOnlyWhenItIsServing, because a
	# listener that serves and a job that is told about it are two facts and only
	# the pair of them is the feature.
	if [ -n "$actions_cache_url" ]; then
		runner_env+=("BILLET_ACTIONS_CACHE_URL=$actions_cache_url")
	fi
	# BILLET_ADAPTER_ENV_END
fi
# A TIER WITH ONLY THE NPM CACHE STILL NEEDS THE AUTHORITY IN THE RUNNER'S
# ENVIRONMENT: Node reads NODE_EXTRA_CA_CERTS and never the system store, and the
# remapped registry presents the node's leaf. The job-started hook is the Actions
# cache's, for containers, which never meet the npm remap.
# BILLET_NPM_ENV_BEGIN
if [ -n "$npm_cache_active" ] && [ -z "$actions_cache_active" ]; then
	# EVERY VARIABLE A CLIENT HONOURS, as the Actions hook publishes them: Python's
	# requests reads its own bundle and never SSL_CERT_FILE, and curl prefers
	# CURL_CA_BUNDLE where it is set. The bundle carries the distribution roots,
	# so no client loses the trust it had.
	runner_env+=("NODE_EXTRA_CA_CERTS=$actions_ca_path" "SSL_CERT_FILE=$actions_ca_path"
		"REQUESTS_CA_BUNDLE=$actions_ca_path" "CURL_CA_BUNDLE=$actions_ca_path")
fi
# BILLET_NPM_ENV_END
if [ -n "$registry_mirrors_json" ]; then
	runner_env+=("BILLET_REGISTRY_MIRRORS_JSON=$registry_mirrors_json")
fi
if [ -n "$registry_mirrors_ca_file" ]; then
	runner_env+=("BILLET_REGISTRY_MIRRORS_CA_FILE=$registry_mirrors_ca_file")
fi
# THE CONTAINER HOOK, ONLY WHERE IT HAS SOMETHING TO ADD: the docker shim under
# interception, the Go cache helper under the go cache. Every other tier keeps
# the runner's built-in docker path; this one runs GitHub's reference of it plus
# those mounts.
if { [ -n "$actions_cache_active" ] && [ -n "$actions_ca_path" ] && [ -n "$actions_hook_path" ]; } ||
	[ -n "$guest_go" ]; then
	runner_env+=("ACTIONS_RUNNER_CONTAINER_HOOKS=/usr/local/lib/billet/container-hook/index.js")
fi
# BILLET_SHARED_ENV_END
# THE JOB-COMPLETED HOOK ASKS THE GUEST MONITOR FOR ITS FINAL BATCH, only where
# one was started. The runner runs it after the job's last step and before GitHub
# records the job complete, so the batch reaches the node before the destroy is
# sent; SIGTERM after the runner exits is the second path. The hook waits a
# bounded time and always exits 0, and an image without it names no hook.
# BILLET_GUEST_MONITOR_HOOK_BEGIN
GUEST_MONITOR_HOOK="${GUEST_MONITOR_HOOK:-/usr/local/lib/billet/job-completed-hook.sh}"
if [ -n "$guest_monitor_pid" ] && [ -x "$GUEST_MONITOR_HOOK" ]; then
	runner_env+=("ACTIONS_RUNNER_HOOK_JOB_COMPLETED=$GUEST_MONITOR_HOOK")
fi
# BILLET_GUEST_MONITOR_HOOK_END
# THE JOB-STARTED HOOK SAYS HOW TO ATTACH, only where the server was started, and STANDS IN FRONT
# of a hook already named above rather than replacing it: the runner runs one, and the Actions
# cache's is what makes the job's trust bundle. The one behind it is the answer for the job.
# BILLET_GUEST_ATTACH_HOOK_BEGIN
GUEST_ATTACH_HOOK="${GUEST_ATTACH_HOOK:-/usr/local/lib/billet/job-started-hook.sh}"
if [ -n "$guest_attach_started" ] && [ -x "$GUEST_ATTACH_HOOK" ]; then
	for guest_attach_index in "${!runner_env[@]}"; do
		if [[ ${runner_env[$guest_attach_index]} == ACTIONS_RUNNER_HOOK_JOB_STARTED=* ]]; then
			runner_env[guest_attach_index]="BILLET_JOB_STARTED_NEXT=${runner_env[$guest_attach_index]#ACTIONS_RUNNER_HOOK_JOB_STARTED=}"
		fi
	done
	runner_env+=("ACTIONS_RUNNER_HOOK_JOB_STARTED=$GUEST_ATTACH_HOOK")
	if [ -n "$guest_attach_hold" ]; then
		runner_env+=("BILLET_ATTACH_HOLD=$guest_attach_hold")
	fi
	# ALL THREE OR NONE: a command missing its port or its key is one a user cannot check.
	if [ -n "$guest_attach_ssh_host" ] && [ -n "$guest_attach_ssh_port" ] && [ -n "$guest_attach_ssh_host_key" ]; then
		runner_env+=("BILLET_ATTACH_SSH_HOST=$guest_attach_ssh_host" "BILLET_ATTACH_SSH_PORT=$guest_attach_ssh_port"
			"BILLET_ATTACH_SSH_HOST_KEY=$guest_attach_ssh_host_key")
	fi
fi
# BILLET_GUEST_ATTACH_HOOK_END

# THE ENVIRONMENT CROSSES ON DESCRIPTOR 3, NEVER IN AN ARGUMENT LIST (#352). It
# carries the registration and the cache bearer, and setpriv's and env's argv are
# readable by every process in the guest until each execs the next. The here-
# document reaches billet-exec-env through a pipe or an unlinked file, and printf
# is a builtin, so no process on the way to the runner carries a value in argv.
# A value holding a newline cannot travel one line per variable, so it refuses
# the launch, naming the variable and never the value, and the steps below run
# as for a failed job. EXEC_ENV is a defaulted variable, set above, so a test
# executes this stanza against the real helper.
set +e
# BILLET_AGENT_LAUNCH_BEGIN
launch_refused=""
for entry in "${runner_env[@]}"; do
	if [[ "$entry" == *$'\n'* ]]; then
		log "${entry%%=*} holds a newline, which cannot reach the runner; refusing the launch"
		launch_refused=1
	fi
done
# SERIALIZED AND CHECKED BEFORE THE LAUNCH, so the terminator the here-document
# appends can never follow a stream that was cut short.
if [ -z "$launch_refused" ] && ! runner_env_stream=$(printf '%s\n' "${runner_env[@]}"); then
	log "the runner's environment could not be written out; refusing the launch"
	launch_refused=1
fi
if [ -n "$launch_refused" ]; then
	job_status=1
else
	setpriv --reuid=runner --regid=runner --init-groups --inh-caps=-all -- \
		env -i "$EXEC_ENV" "${cmd[@]}" 3<<BILLET_RUNNER_ENV
$runner_env_stream
end
BILLET_RUNNER_ENV
	job_status=$?
fi
# BILLET_AGENT_LAUNCH_END
set -e

# THE MONITOR IS STOPPED ONCE THE RUNNER HAS EXITED, before the image store is
# settled: SIGTERM asks for its final batch (a no-op if the hook already took
# it), and it owes an exit within 3 s (measured 2026-10-11 in a real job: 141 ms).
# It is waited for that long and no longer, then killed, and nothing here touches
# job_status or can end the agent.
#
# SIGNALLED ONLY WHILE THIS SHELL STILL HOLDS IT AS A RUNNING JOB. bash reaps an
# exited child as soon as it exits, and from then on its pid is the kernel's to
# give to another process, which this agent, running as root, would kill. A
# child bash has not reaped is alive or a zombie, and either way the pid is still
# its own. A listing that could not be read is not proof, and signals nothing.
# BILLET_GUEST_MONITOR_STOP_BEGIN
guest_monitor_running() {
	local running
	running=$(jobs -rp) || return 1
	[[ $'\n'"$running"$'\n' == *$'\n'"$guest_monitor_pid"$'\n'* ]]
}
if [ -n "$guest_monitor_pid" ] && guest_monitor_running; then
	kill -s TERM "$guest_monitor_pid" 2>/dev/null || true
	# MICROSECONDS, so the wait is 3 s and not "until the clock's second turns".
	# The count, about five seconds of polls, bounds it on a shell with no
	# EPOCHREALTIME, where the clock reads 0.
	guest_monitor_now=${EPOCHREALTIME:-0}
	guest_monitor_deadline=$((${guest_monitor_now//[!0-9]/} + 3000000))
	guest_monitor_polls=0
	while [ "$guest_monitor_polls" -lt 100 ] && guest_monitor_running; do
		guest_monitor_now=${EPOCHREALTIME:-0}
		if [ "${guest_monitor_now//[!0-9]/}" -ge "$guest_monitor_deadline" ]; then
			break
		fi
		# A SLEEP THAT FAILED ENDS THE WAIT, not the agent: set -e is back on here.
		sleep 0.05 || break
		guest_monitor_polls=$((guest_monitor_polls + 1))
	done
	if guest_monitor_running; then
		log "the guest monitor did not exit within 3 s of SIGTERM; killing it"
		kill -s KILL "$guest_monitor_pid" 2>/dev/null || true
	fi
fi
# BILLET_GUEST_MONITOR_STOP_END

# Stop the socket too, or a late connection would re-activate the service.
systemctl stop billet-actions-proxy.socket billet-actions-proxy.service 2>/dev/null || true
systemctl stop billet-actions-cache-adapter.socket \
	billet-actions-cache-adapter.service 2>/dev/null || true
systemctl stop billet-cache-relay.socket billet-cache-relay.service 2>/dev/null || true

/usr/local/bin/billet-docker-cache complete "$job_status"

# GitHub has already recorded every recognized one-job result. Preserve the
# runner service's exit contract after using its richer code as a cache gate.
service_status=$(/usr/local/bin/billet-docker-cache service-status "$job_status") ||
	service_status=$job_status
exit "$service_status"
AGENT

	# NOT ENABLED: the agent starts it, on a guest whose tier says so, and every other guest has
	# nothing listening on its vsock.
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-attach.service" <<'UNIT'
[Unit]
Description=billet: serve a terminal in this job's VM over vsock

[Service]
Type=exec
ExecStart=/usr/libexec/billet/billet guest attach-serve
Restart=no
StandardOutput=journal
StandardError=journal
UNIT

	# A WORKSPACE'S TERMINAL (#511), NOT ENABLED EITHER: its agent starts it once the
	# checkout is mounted, with the link it names pointed at the checkout. The runner
	# account owns the checkout, and is attach-serve's own default.
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-attach-workspace.service" <<'UNIT'
[Unit]
Description=billet: serve a terminal in this workspace's VM over vsock

[Service]
Type=exec
ExecStart=/usr/libexec/billet/billet guest attach-serve --dir /run/billet/checkout --secrets /run/billet/secrets
Restart=on-failure
StandardOutput=journal
StandardError=journal
UNIT

	# THE CHECKOUT SERVICE (#1039), NOT ENABLED EITHER: a workspace's agent starts it once
	# the checkout is mounted, with the link it names pointed at the checkout. Root, which
	# alone may bind its vsock port below 1024 and hold the checkout's writes; it runs git as
	# the checkout's owner, never as root. Restarted whenever it ends, and it lets go at its
	# start of any freeze one that ended left.
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-checkout.service" <<'UNIT'
[Unit]
Description=billet: say what this workspace's checkout holds to its host over vsock
# ALWAYS STARTED AGAIN, however often it ends: a service that ended holding a freeze lets
# go of it only at its next start.
StartLimitIntervalSec=0

[Service]
Type=exec
ExecStart=/usr/libexec/billet/billet guest checkout serve --checkout /run/billet/checkout
Restart=always
RestartSec=1
StandardOutput=journal
StandardError=journal
UNIT

	# THE CLONE'S STATUS SERVICE (#1150), NOT ENABLED EITHER: a workspace's agent starts it
	# before it clones the repository into the checkout, so the host can ask what became of
	# the clone. Root, which alone may bind its vsock port below 1024; it reads the
	# outcome `billet guest clone run` records and writes nothing. Restarted whenever it
	# ends.
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-clone.service" <<'UNIT'
[Unit]
Description=billet: tell this workspace's host what became of its clone over vsock
StartLimitIntervalSec=0

[Service]
Type=exec
ExecStart=/usr/libexec/billet/billet guest clone serve
Restart=always
RestartSec=1
StandardOutput=journal
StandardError=journal
UNIT

	# THE SECRETS' RECEIVER (#1008, ADR-043), NOT ENABLED EITHER: a fork's hold starts it
	# once the fork is proved unique and before it answers its proof, and waits for it to
	# listen (Type=notify), so the proof says a receiver is there. Root, which alone may
	# bind its vsock port below 1024, restarted whenever it ends, and with no private mount
	# namespace, so the ramfs it holds a workspace's secrets in is the guest's own.
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-secrets.service" <<'UNIT'
[Unit]
Description=billet: receive this workspace's secrets from its host over vsock

[Service]
Type=notify
NotifyAccess=main
ExecStart=/usr/libexec/billet/billet guest secrets serve
Restart=always
RestartSec=1
TimeoutStartSec=15s
StandardOutput=journal
StandardError=journal
UNIT

	# A WORKSPACE'S CODING AGENT (#1151), NOT ENABLED EITHER: its agent starts it, last in a
	# workspace's start, with the request it writes. A oneshot that remains, so the tmux server
	# the start leaves running stays in this unit's cgroup when the start returns, rather than
	# the agent's, which systemd ends when the agent exits. NOTHING ELSE RUNS IN ITS CGROUP: its
	# session's state, a settle's end and the settle's idle marker each take that cgroup holding
	# a process to mean the agent is there, so the agent's supervisor is a unit of its own. ITS
	# RELOAD IS THE SUPERVISOR'S RESTART (#1391): systemd refuses to reload a unit that is not
	# active, so a stop stays a stop, and runs the reload in this cgroup; the start it runs acts
	# only on the attempt the supervisor's restart names, under the start's own lock.
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-coding-agent.service" <<'UNIT'
[Unit]
Description=billet: start this workspace's coding agent in tmux

[Service]
Type=oneshot
RemainAfterExit=yes
TimeoutStopSec=5
ExecStart=/usr/libexec/billet/billet guest agent start --request /run/billet/agent-start.json
ExecReload=/usr/libexec/billet/billet guest agent start --request /run/billet/agent-start.json --restart /run/billet/agent-restart
StandardOutput=journal
StandardError=journal
UNIT

	# THE CODING AGENT'S STATE SERVICE (#1324), NOT ENABLED EITHER: a workspace's agent starts
	# it before the coding agent's own start, so the host can ask what the agent is doing.
	# Root, which alone may bind its vsock port below 1024 and read the hooks' record in the
	# agent's own directory; it reads whether the agent's unit's cgroup holds a process, asks
	# no tmux, and writes nothing. Restarted whenever it ends.
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-agent-state.service" <<'UNIT'
[Unit]
Description=billet: tell this workspace's host what its coding agent is doing over vsock
StartLimitIntervalSec=0

[Service]
Type=exec
ExecStart=/usr/libexec/billet/billet guest agent serve
Restart=always
RestartSec=1
StandardOutput=journal
StandardError=journal
UNIT

	# THE CODING AGENT'S SUPERVISOR (#1391), NOT ENABLED EITHER: a workspace's agent starts it
	# beside the state service. Root, OUTSIDE THE AGENT'S UNIT'S CGROUP, which it watches with
	# the agent's attempt; when the agent ends unexpectedly, it restarts the agent's unit on a
	# resume of its conversation, backed off, at most five times in a row, and records what it
	# decided for the state service. Restarted whenever it ends; its count is in its record.
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-agent-supervise.service" <<'UNIT'
[Unit]
Description=billet: start this workspace's coding agent again after it crashes
StartLimitIntervalSec=0

[Service]
Type=exec
ExecStart=/usr/libexec/billet/billet guest agent supervise
Restart=always
RestartSec=1
StandardOutput=journal
StandardError=journal
UNIT

	# A WORKSPACE OWNER'S HOME (#513, ADR-017): the directory the receiver mounts it on, root's
	# and empty in every image, since a home is never mounted over files; and the coding
	# agents' configuration directories in it, which every login shell of the runner account
	# names once the home is mounted (the directories are its, 0700, and nobody else's test
	# finds them), so the agent a person starts from the terminal shares the home too.
	install -d -m 0755 "$rootfs/var/lib/billet/home"
	install -m 0644 /dev/stdin "$rootfs/etc/profile.d/billet-agent-home.sh" <<'PROFILE'
# billet: a workspace's coding agents keep their configuration in the owner's home (#513).
# Only for the account the home is given to (-O), and only on the mounted home: a
# directory of the guest's own disk is never where a sign-in goes. An NFS home's store
# forces its access point's uid on everything (#1178), so its directory is nobody's here:
# it is the runner account's, and that account's alone, when it may write it.
# Codex keeps its own home on the VM's disk, its default ~/.codex, whose auth.json and
# config.toml the agent's start links into the shared home's codex/.
if [ "$(id -un 2>/dev/null)" = runner ] && mountpoint -q /var/lib/billet/home 2>/dev/null &&
	{ [ -O /var/lib/billet/home/claude ] || { [ "$(stat -f -c %T /var/lib/billet/home 2>/dev/null)" = nfs ] &&
		[ -d /var/lib/billet/home/claude ] && [ -w /var/lib/billet/home/claude ]; }; }; then
	export CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude
fi
PROFILE

	# THE CODING AGENT'S MANAGED SETTINGS (#1151, #519), which no user or project setting
	# overrides: the binary stays as its component's checksum proved it, never updated in
	# place, and its hooks tell billet's guest command what state it is in (working, waiting
	# for the person, finished), the guest's own word, which decides nothing in billet and
	# never fails the hook. Read at /etc/claude-code/managed-settings.json on Linux
	# (code.claude.com/docs/en/managed-settings, read 2026-12-02).
	install -d -m 0755 "$rootfs/etc/claude-code"
	install -m 0644 /dev/stdin "$rootfs/etc/claude-code/managed-settings.json" <<'SETTINGS'
{
  "env": {
    "DISABLE_AUTOUPDATER": "1"
  },
  "hooks": {
    "UserPromptSubmit": [
      {"hooks": [{"type": "command", "command": "/usr/libexec/billet/billet guest agent report working"}]}
    ],
    "Notification": [
      {"hooks": [{"type": "command", "command": "/usr/libexec/billet/billet guest agent report waiting"}]}
    ],
    "Stop": [
      {"hooks": [{"type": "command", "command": "/usr/libexec/billet/billet guest agent report finished"}]}
    ]
  }
}
SETTINGS

	# THE BROWSER ENGINE (#1021), NOT ENABLED EITHER: the agent starts it where the node
	# asks, and only on a fork its hold has made unique, so no browser runs in a golden
	# (ADR-017). Chrome runs as an account of its own, never root, so its sandbox is its
	# own; Chrome itself is the licensed google-chrome component (#584).
	chroot "$rootfs" /bin/bash -euxc "
		id billet-browser >/dev/null 2>&1 ||
			useradd --system --create-home --home-dir /var/lib/billet-browser --shell /usr/sbin/nologin billet-browser
	"
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-guest-browser.service" <<'UNIT'
[Unit]
Description=billet: run the browser engine in this guest over vsock

[Service]
Type=exec
ExecStart=/usr/libexec/billet/billet guest browser serve
Restart=no
StandardOutput=journal
StandardError=journal
UNIT

	install -m 0644 /dev/stdin "$rootfs/etc/systemd/system/billet-agent.service" <<'UNIT'
[Unit]
Description=billet: start the GitHub Actions runner from the metadata service
# AFTER THE NETWORK, because the registration is read over it. A guest that started
# this first would exhaust its retries before eth0 had an address.
After=network-online.target
Wants=network-online.target

[Service]
Type=exec
ExecStart=/usr/local/bin/billet-agent
# ONE JOB, ONE GUEST. The runner exits when its job is done and the microVM is
# destroyed with it, so a restart would register a second runner against a
# registration that has already been consumed.
Restart=no
# BOTH NAMES, SAME VALUE, which is what github's own image does. The toolkit reads
# only RUNNER_TOOL_CACHE; the runner itself also honours AGENT_TOOLSDIRECTORY, an
# azure-pipelines inheritance -- and an image that sets one but not the other
# behaves differently depending on which layer resolves the path first.
Environment=RUNNER_TOOL_CACHE=/opt/hostedtoolcache
Environment=AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache
# journal+console, NOT journal ALONE, AND THIS IS A DEBUGGABILITY DECISION.
#
# A microVM has no console anybody normally reads and no way in: if the agent
# refuses its metadata, or cannot reach the service, the explanation lands in a
# journal inside a guest that is about to be destroyed. What an operator sees is a
# VM that started and ran nothing, with the reason already deleted.
#
# Sending it to the console costs nothing in production -- billet passes no
# console= to the guest, so there is nowhere for it to go -- and it is the entire
# difference between a boot test that can read the agent's verdict and one that
# can only observe that systemd executed something. Type=exec reports Started for
# a process that exits immediately, which the agent itself carries a paragraph
# about, so "Started billet-agent.service" is not evidence of anything.
StandardOutput=journal+console
StandardError=journal+console

[Install]
WantedBy=multi-user.target
UNIT

	echo "=== 5/6 boot configuration ==="
	install -m 0644 /dev/stdin "$rootfs/etc/systemd/network/10-eth0.network" <<'NET'
[Match]
Name=eth0

[Network]
# DHCP, because the address belongs to the bridge rather than to billet. A
# deployment whose bridge hands out no addresses has to say so another way, and
# `billet check` proves the bridge exists rather than that it serves.
DHCP=yes

[DHCPv4]
# KEY THE LEASE ON THE MAC, NOT A DUID. networkd's default client identifier is a
# DUID derived from /etc/machine-id, and every clone of one image starts from the
# same filesystem -- so with a DUID two guests can present the same client
# id and dnsmasq hands them the same address, which is the collision that stalled
# large downloads. The firecracker backend now gives each guest a stable MAC
# derived from its tap (unique among live guests, reused only after one exits), so
# keying DHCP on the MAC makes each live guest's lease unique AND lets a later guest
# reusing that tap renew the same address instead of consuming another -- bounding
# pool use by concurrency rather than by launch count, which a per-boot-unique DUID
# would not.
ClientIdentifier=mac

# THE METADATA SERVICE IS LINK-LOCAL and is not on the bridge's subnet, so it needs a
# route of its own. The agent adds one too; having it here means the guest can reach
# the service before anything has run.
[Route]
Destination=169.254.169.254/32
Scope=link
NET

	chroot "$rootfs" /bin/bash -euxc '
		systemctl disable docker.service docker.socket 2>/dev/null || true
		systemctl enable systemd-networkd systemd-resolved billet-agent
		# A CONSOLE THAT GOES NOWHERE COSTS BOOT TIME. billet passes no console= to
		# the guest, so a getty on ttyS0 would spin against a device nothing reads.
		systemctl mask getty@tty1.service serial-getty@ttyS0.service
		systemctl mask systemd-resolved-monitor.service 2>/dev/null || true
		grep -q "^RUNNER_TOOL_CACHE=" /etc/environment ||
			printf "RUNNER_TOOL_CACHE=/opt/hostedtoolcache\nAGENT_TOOLSDIRECTORY=/opt/hostedtoolcache\n" >>/etc/environment
		echo billet-guest >/etc/hostname
		printf "127.0.0.1 localhost\n127.0.1.1 billet-guest\n::1     localhost ip6-localhost ip6-loopback\n" >/etc/hosts
		# ROOT CANNOT LOG IN. Nothing should be logging into a guest that exists for
		# one job, and an account with no password is not the same as a locked one.
		passwd -l root
	'

	# THE RUNNER'S HOME IS HANDED TO IT LAST, after every step that installs into
	# the image. HOME=/root alone was not enough: a build with it still left
	# /home/runner/.config/NuGet to root (2026-09-21, from v0.12.3; the gate
	# refused it), written during the toolcache step. Whatever writes there,
	# nothing after this does, and check-guest-image.sh proves it.
	chroot "$rootfs" chown -R runner:runner /home/runner

	echo "=== 6/6 filesystem ==="

	# MEASURED WHILE IT IS STILL MOUNTED, because that is the only moment the used
	# figure is readable at all. An unmounted image file reports its allocated
	# size, which says nothing about how full it is.
	#
	# THIS MARGIN IS FOR THE BUILD, NOT FOR THE JOB, and the distinction is worth
	# stating because the obvious reading is wrong. A job does NOT run in whatever
	# is left here: the backend clones this image, resizes the clone to the tier's
	# `disk` and runs resize2fs on it before the guest boots, so the space a job
	# gets is the tier's number. Sizing this image for a job's working set would
	# make every generation carry space the clone is going to add anyway.
	#
	# What the margin protects is the build itself. ext4 needs room to complete
	# metadata operations, and a filesystem written to the last block fails in the
	# middle of an install step rather than reporting that it is full.
	local used_mb free_mb
	used_mb=$(df -BM --output=used "$rootfs" | tail -1 | tr -dc '0-9')
	free_mb=$(df -BM --output=avail "$rootfs" | tail -1 | tr -dc '0-9')

	echo "contents: ${used_mb}M used, ${free_mb}M free of ${SIZE_MB}M"

	if [ "$free_mb" -lt "$MIN_FREE_MB" ]; then
		echo "" >&2
		echo "this image has ${free_mb}M free and the build needs at least ${MIN_FREE_MB}M." >&2
		echo "" >&2
		echo "The contents measured ${used_mb}M. Raise SIZE_MB to at least" >&2
		echo "$((used_mb + MIN_FREE_MB))M, or install less." >&2
		echo "" >&2
		echo "Refusing here rather than publishing: a filesystem written to its last" >&2
		echo "block fails inside whichever install step overflows it next time, with a" >&2
		echo "message about that package rather than about this number." >&2
		exit 1
	fi

	# READ WHILE THE IMAGE IS STILL MOUNTED. Everything below describes the image
	# from files INSIDE it, and after the unmount `$rootfs` is an empty directory
	# on the host -- so a read that happens after it finds nothing and the build
	# stops with "could not read the guest contract", which blames the agent for
	# the ordering of this function. Moving the filesystem creation to the start of
	# the build turned every read of the finished tree into a read through a
	# mountpoint, and this is the one that had not moved with it.
	local contract
	contract=$(read_guest_contract "$rootfs")

	# THE SOURCE MANIFEST, beside the image for its release to carry (#584).
	install -m 0644 "$rootfs/opt/billet/IMAGE_SOURCES.tsv" "$WORK/image-sources.tsv"

	unmount_rootfs

	# CHECKED AFTER THE LAST UNMOUNT, which is what makes the image growable. A node
	# grows every clone with resize2fs before boot, and resize2fs refuses a
	# filesystem whose last check is older than its last mount: mkfs stamps the
	# check time, the build mounts it a moment later, and when that moment crossed
	# a second boundary every launch failed with "Please run 'e2fsck -f' first"
	# (2026-09-26). A forced check stamps a newer time and proves the filesystem.
	# e2fsck exits 0 when clean and 1 when it corrected something; 4 and above
	# mean it could not, and that image must not be published.
	local fsck_status=0
	e2fsck -f -y "$img" >&2 || fsck_status=$?
	if [ "$fsck_status" -ge 4 ]; then
		echo "e2fsck could not make $img consistent (exit $fsck_status); refusing to publish it" >&2
		exit 1
	fi

	echo "built $img ($(du -h "$img" | cut -f1))"

	# EVERY COMPONENT THE IMAGE LEAVES OUT IS COMPLETED ON A COPY BEFORE THE IMAGE
	# IS DESCRIBED (#584), which is what proves a deployment can complete it and
	# measures the space each needs. COMPLETION_TRIAL=skip is for a hand-run build
	# with no route to the vendors; its manifest is then refused, because a node
	# cannot complete an image whose components declare no space.
	if [ "${COMPLETION_TRIAL:-run}" = skip ]; then
		echo "COMPLETION_TRIAL=skip: no trial completion, so no manifest can describe this image" >&2
		rm -f "$WORK/components.json"
	else
		echo "=== trial completion of what the image leaves out ==="
		trial_completion "$img"
	fi

	# NOTHING AFTER THE TRIAL ASKS GITHUB'S API, and nothing is published while a copy
	# of the token remains: a publication replaces the trap that would retry this.
	forget_github_credentials || exit 1

	# WHAT WAS ACTUALLY BUILT, WRITTEN WHERE SOMETHING ELSE CAN READ IT.
	#
	# RUNNER_VERSION may have arrived empty and been resolved from the pinned file
	# a hundred lines above, so the caller's environment does not necessarily say
	# what this image contains — only this process knows. A publisher describing
	# the image from its own inputs would put the REQUESTED version in the manifest
	# and the INSTALLED one on the disk, and those differ exactly when the request
	# was blank, which is the normal scheduled case.
	#
	# THE CONTRACT IS READ BACK OUT OF THE AGENT THAT WAS INSTALLED, not restated
	# here. The agent is embedded in a QUOTED heredoc — deliberately, so nothing in
	# it is interpolated — which means its `WANT_CONTRACT=` is a literal the outer
	# script cannot see. Restating it here would create a second copy that drifts
	# silently, and the drift is invisible in the worst way: the manifest would
	# advertise a contract the image does not speak, a node would accept the image
	# on that basis, and the guests would boot and never report.
	cat >"$WORK/build-info.env" <<INFO
RUNNER_VERSION=$RUNNER_VERSION
GUEST_CONTRACT=$contract
ARCH=$(uname -m)
IMAGE_NAME=$IMAGE_NAME
IMAGE_FILE=$img
LEFT_OUT="${COMPONENTS% }"
INFO

	echo "recorded $WORK/build-info.env"

	if [ "$PUBLISH" != "yes" ]; then
		echo "PUBLISH=no, so it was not written to ceph"
		return
	fi

	# THE MANUAL PATH PASSES THE SAME CONTENTS GATE AS THE RELEASE WORKFLOW. This
	# script is the documented custom and air-gapped publisher, so leaving the gate
	# only in GitHub Actions would let the path an operator actually runs publish an
	# image that the automated path refuses.
	"$SCRIPT_DIR/check-guest-image.sh" "$img"

	publish "$img"
}

# THE CLUSTER-WIDE PUBLISH LOCK, held by whatever is about to write the image.
#
# IT LIVES HERE RATHER THAN IN THE SCHEDULED WRAPPER, because this is the script that
# writes. A lock in the wrapper protected the timer's path and left the documented
# normal use -- running this by hand -- writing into the same head image with no
# coordination at all, which is exactly the corruption it was added to prevent.
#
# A dedicated 1MB image rather than a lock on the golden image itself: mapping an
# image takes an automatic exclusive-lock on it (measured -- the head carries an
# `auto <id>` locker while mapped), so locking the thing being written collides with
# the write. It is created with `layering` alone because Ceph documents the
# `exclusive-lock` FEATURE as incompatible with these advisory lock commands.
#
# MEASURED SEMANTICS: `lock add` returns 0 when taken and 16 when anyone holds it,
# including the same cookie, so it is not re-entrant; `lock rm` returns 0, or 2 when
# there was nothing to release; and the lock is NOT a lease -- it outlives the process
# that took it, and breaking it fences nothing. So every `lock rm` passes
# --rbd_blocklist_on_break_lock false: by default Ceph blocklists the locker, which is
# the `lock add` that already exited, for an OSD map epoch and nothing else (#845).
LOCK_IMAGE="${LOCK_IMAGE:-$IMAGE_POOL/.publish-lock}"
LOCK_COOKIE="billet-build-$(hostname -s 2>/dev/null || echo unknown)-$$-$(date -u +%s)"

# STALE_AFTER is when a held lock stops being believed.
#
# BECAUSE A LEAKED LOCK IS OTHERWISE PERMANENT, and that is the failure this bound
# exists for rather than a tidiness setting. Bash does not run an EXIT trap when it is
# killed by an untrapped signal, so a systemd timeout, a `kill`, or a power loss
# leaves the lock held by a process that no longer exists -- and since a refusal never
# breaks a lock, EVERY later build on EVERY node refuses too. Forever. The fleet then
# stops being rebuilt, and thirty days after a runner release it stops being sent
# jobs, which is precisely the outage this whole mechanism exists to prevent.
#
# Six hours is chosen against the unit that runs this: TimeoutStartSec is two, so no
# scheduled build can still be alive at six, and a hand-run build that has taken six
# hours has failed in some other way. Breaking one that IS alive would put two writers
# on one image, so the bound is deliberately far past any real run.
STALE_AFTER="${STALE_AFTER:-21600}"

take_publish_lock() {
	rbd --id "$CEPH_USER" create "$LOCK_IMAGE" --size 1 --image-feature layering \
		>/dev/null 2>&1 || true

	if rbd --id "$CEPH_USER" lock add "$LOCK_IMAGE" "$LOCK_COOKIE" >/dev/null 2>&1; then
		install_publish_traps

		echo "holding the cluster publish lock as $LOCK_COOKIE"

		return 0
	fi

	local held age
	held=$(rbd --id "$CEPH_USER" lock ls "$LOCK_IMAGE" --format json 2>/dev/null || echo '[]')
	age=$(printf '%s' "$held" | jq -r --argjson now "$(date -u +%s)" \
		'.[0].id // "" | capture("-(?<t>[0-9]+)$") | ($now - (.t | tonumber))' 2>/dev/null || echo "")

	if [ -n "$age" ] && [ "$age" -gt "$STALE_AFTER" ] 2>/dev/null; then
		local id locker
		id=$(printf '%s' "$held" | jq -r '.[0].id')
		locker=$(printf '%s' "$held" | jq -r '.[0].locker')

		echo "the publish lock has been held by $id for ${age}s, which is longer than any" >&2
		echo "build can run; breaking it and taking it" >&2

		rbd --id "$CEPH_USER" --rbd_blocklist_on_break_lock false lock rm "$LOCK_IMAGE" "$id" "$locker" >/dev/null 2>&1 || true

		if rbd --id "$CEPH_USER" lock add "$LOCK_IMAGE" "$LOCK_COOKIE" >/dev/null 2>&1; then
			install_publish_traps

			return 0
		fi
	fi

	local holder
	holder=$(printf '%s' "$held" |
		jq -r '.[0] | "\(.id) (client \(.locker) at \(.address))"' 2>/dev/null || true)

	echo "another node is already publishing to $IMAGE_POOL/$IMAGE_NAME: ${holder:-unknown holder}." >&2
	echo "This build is stopping rather than writing the same image concurrently. If that" >&2
	echo "holder is gone and this persists, clear it with:" >&2
	echo "  rbd --id $CEPH_USER --rbd_blocklist_on_break_lock false lock rm $LOCK_IMAGE '<id>' '<locker>'" >&2

	exit 1
}

# ONE HANDLER FOR EVERYTHING THIS HAS TO UNDO, and one place that installs it.
#
# THE BUG THIS REPLACES LEAKED THE LOCK ON EVERY SUCCESSFUL PUBLISH. take_publish_lock
# installed `trap release_publish_lock EXIT`, and then publish() installed
# `trap 'unmap_image "$dev"' EXIT` -- which REPLACES it, because bash keeps one
# action per signal -- and finally ran `trap - EXIT`, removing that too.
# release_publish_lock was never called explicitly, so the lock survived every
# normal run. It is not a lease, so every publisher on every node then refused for
# six hours, and the operator's only clue was a message about a holder that had
# finished successfully hours earlier.
#
# Two traps for one signal is the trap, so to speak: there is now one handler, it
# does everything, and nothing is allowed to install a second.
publish_cleanup() {
	local status=$?

	if [ -n "${MAPPED_DEV:-}" ]; then
		unmap_image "$MAPPED_DEV"
		MAPPED_DEV=""
	fi

	release_publish_lock

	return "$status"
}

# A SIGNAL HANDLER THAT DOES NOT EXIT LETS THE SCRIPT CARRY ON WITHOUT THE LOCK.
#
# A bash TERM or INT trap does not terminate the shell by itself. The previous
# version returned from release_publish_lock and execution resumed -- so a build
# that was signalled mid-publish would release the lock, keep writing the image,
# and let a second publisher take the lock and write it too. Concurrent writers,
# which is the one thing this lock exists to prevent, reached by way of the
# cleanup.
#
# Re-raising with the default handler is what makes the exit status honest to
# whatever is watching, which for the scheduled path is systemd.
install_publish_traps() {
	trap publish_cleanup EXIT

	trap 'publish_cleanup; trap - TERM; kill -TERM $$' TERM
	trap 'publish_cleanup; trap - INT; kill -INT $$' INT
}

release_publish_lock() {
	local locker
	locker=$(rbd --id "$CEPH_USER" lock ls "$LOCK_IMAGE" --format json 2>/dev/null |
		jq -r --arg c "$LOCK_COOKIE" '.[] | select(.id == $c) | .locker' 2>/dev/null || true)

	if [ -n "$locker" ]; then
		rbd --id "$CEPH_USER" --rbd_blocklist_on_break_lock false lock rm "$LOCK_IMAGE" "$LOCK_COOKIE" "$locker" >/dev/null 2>&1 || true
	fi
}

# unmap_image releases a mapping on the way out, however this script is leaving.
#
# Best-effort by design: it runs on the failure path, where the useful message is the
# one about what actually went wrong rather than a second one about the cleanup.
unmap_image() {
	if [ -n "${1:-}" ]; then
		rbd --id "$CEPH_USER" device unmap "$1" 2>/dev/null || true
	fi
}

# refuse_another_machine ends the build unless every generation of IMAGE_NAME is known
# to be this machine's, as an import through `billet images pull` requires (ADR-022):
# one image holds one machine, so a site's x64 and arm64 nodes cannot share one by
# naming it, and an older billet, which resolves by contract alone, never meets a
# generation of another. A generation with no record may be of either, and is refused
# rather than guessed at: `billet images pull` learns it from the generation itself.
#
# ANYTHING IT COULD NOT READ IS REFUSED TOO, because this is what stands between a
# build on the wrong machine and a fleet's image.
refuse_another_machine() {
	local rbd=(rbd --id "$CEPH_USER") snaps gen said status errors
	if ! snaps=$("${rbd[@]}" -p "$IMAGE_POOL" snap ls "$IMAGE_NAME" --format json); then
		echo "could not list the generations of $IMAGE_POOL/$IMAGE_NAME to hold them to $MACHINE" >&2
		exit 1
	fi
	# EVERY NAME ceph.ParseGeneration TAKES FOR ONE, trimmed as it trims, whose time parser
	# also accepts a fraction of a second, and any it would refuse for a date it cannot
	# read: a generation this skipped is one this could write another machine beside.
	if ! snaps=$(jq -er '[.[].name | gsub("^\\s+|\\s+$"; "") | select(test("^g[0-9]{14}([.,][0-9]+)?$"))] | join(" ")' <<<"$snaps"); then
		echo "could not read the generations of $IMAGE_POOL/$IMAGE_NAME" >&2
		exit 1
	fi
	errors=$(mktemp)
	# EACH KEY ASKED FOR BY ITS WHOLE NAME, as ceph.GenerationArch asks, AND NO LISTING READ
	# AT ALL. rbd escapes no key: a reference image holds one with a raw newline, from a
	# hand-run publish in August (measured 2026-11-04), so `image-meta list --format json`
	# is refused by jq whole, and in the plain table what follows that newline is a row of
	# whatever it says, which could read as this key's.
	for gen in $snaps; do
		status=0
		said=$("${rbd[@]}" -p "$IMAGE_POOL" image-meta get "$IMAGE_NAME" "billet.arch.$gen" 2>"$errors") || status=$?
		if [ "$status" -ne 0 ]; then
			# grep's THREE ANSWERS: anything but "it says so" is could-not-tell.
			if ! grep -qF "(2) No such file or directory" "$errors"; then
				echo "could not read what $IMAGE_POOL/$IMAGE_NAME records of $gen:" >&2
				cat "$errors" >&2
				rm -f "$errors"
				exit 1
			fi
			said=""
		fi
		if [ -z "$said" ]; then
			echo "$IMAGE_NAME@$gen records no machine, so a generation of $MACHINE cannot join it;" >&2
			echo "run \`billet images pull\` on a node, which learns it from the generation, or" >&2
			echo "set IMAGE_NAME to an image of its own" >&2
			rm -f "$errors"
			exit 1
		fi
		if [ "$said" != "$MACHINE" ]; then
			echo "$IMAGE_NAME@$gen is $said's and this build is $MACHINE's; one image holds one" >&2
			echo "machine, so set IMAGE_NAME to an image of its own" >&2
			rm -f "$errors"
			exit 1
		fi
	done
	rm -f "$errors"
}

# publish writes the image into the pool as a NEW generation.
#
# A NEW SNAPSHOT EVERY TIME, never a moved one. A generation is what running jobs hold
# clones of, and clone v2 lets a parent be removed while its children live — so
# rewriting one in place would change the filesystem underneath a job that is already
# reading it.
publish() {
	local img="$1" gen dev
	gen="g$(date -u +%Y%m%d%H%M%S)"

	# BEFORE THE FIRST WRITE, which is what must not overlap. The build up to here
	# happens in a per-machine workspace and coordinates with nothing.
	take_publish_lock

	local rbd=(rbd --id "$CEPH_USER")

	local want=$((SIZE_MB + 512))

	if ! "${rbd[@]}" -p "$IMAGE_POOL" info "$IMAGE_NAME" >/dev/null 2>&1; then
		"${rbd[@]}" -p "$IMAGE_POOL" create "$IMAGE_NAME" --size "${want}M" --object-size 4M
	else
		refuse_another_machine

		# GROWN IF IT HAS TO BE, because an image that already exists was sized for
		# whatever the last generation needed. Writing a larger filesystem into it
		# fails partway through with `No space left on device` — a corrupt image with
		# a successful-looking build behind it, since the write is the only step that
		# would have said so.
		#
		# EXISTING SNAPSHOTS KEEP THEIR OWN SIZE, so growing the head does not touch a
		# generation a running job holds a clone of.
		local have
		have=$("${rbd[@]}" -p "$IMAGE_POOL" info "$IMAGE_NAME" --format json | jq -r '.size / 1048576 | floor')

		if [ "$have" -lt "$want" ]; then
			echo "growing $IMAGE_POOL/$IMAGE_NAME from ${have}M to ${want}M"
			"${rbd[@]}" -p "$IMAGE_POOL" resize "$IMAGE_NAME" --size "${want}M"
		fi
	fi

	dev=$("${rbd[@]}" device map "$IMAGE_POOL/$IMAGE_NAME")

	# EXIT, NOT RETURN. A RETURN trap fires when a function RETURNS, and `set -e`
	# aborting the script is not a return — so the one case this trap exists for, a
	# failed write partway through, was exactly the case it did not fire in. The
	# golden image then stayed mapped on the build host, and the next run's `device
	# map` added a second mapping of the same image rather than failing, which is how
	# a build host ends up with a dozen of them.
	# RECORDED, NOT TRAPPED. Installing a second EXIT trap here is what silently
	# discarded the lock release; publish_cleanup unmaps whatever this names.
	MAPPED_DEV="$dev"

	# gnudd, NOT dd: Ubuntu 26.04's uutils coreutils does not implement
	# `iflag=direct`, which is the same class of difference that broke `cephadm
	# bootstrap` on this host. See docs/reference/decisions/adr-003-ceph-rbd.md.
	local ddbin=dd
	command -v gnudd >/dev/null 2>&1 && ddbin=gnudd

	"$ddbin" if="$img" of="$dev" bs=4M conv=fsync status=progress

	"${rbd[@]}" device unmap "$dev"
	dev=""
	MAPPED_DEV=""

	# WHAT THE IMAGE LEFT OUT, AND THAT NOTHING WAS INSTALLED (#584), as
	# ceph.SetComponents records it, BEFORE THE SNAPSHOT EXISTS: a generation with no
	# record is read as one that left nothing out, which this one did not, and a
	# deployment that accepts a component refuses to verify one that lacks it. A
	# crash between the two leaves a record for a generation never made, which
	# nothing reads. ITS MACHINE THE SAME WAY, as ceph.SetArch records it: `uname -m`'s
	# spelling, under the name this build holds the publish lock over.
	"${rbd[@]}" -p "$IMAGE_POOL" image-meta set "$IMAGE_NAME" "billet.components.$gen" \
		"$(components_record)"
	"${rbd[@]}" -p "$IMAGE_POOL" image-meta set "$IMAGE_NAME" "billet.arch.$gen" "$MACHINE"

	"${rbd[@]}" -p "$IMAGE_POOL" snap create "$IMAGE_NAME@$gen"

	# WHAT THIS IMAGE ACTUALLY INSTALLED, recorded where anything with cluster access
	# can read it.
	#
	# THE ALTERNATIVE WAS A LIE WAITING TO HAPPEN. The pinned runner version is
	# compiled into the billet binary, so it says what a build WOULD install rather
	# than what the running fleet HAS -- and the moment a scheduled rebuild takes up a
	# newer release, an alarm reading the compiled-in value reports an expiry that is
	# not happening, or misses one that is. The image is the only thing that knows.
	# KEYED BY GENERATION, because a tier boots a generation rather than the head.
	#
	# A single `billet.runner_version` described the LAST BUILD, which is not what any
	# job runs: generations are immutable and promotion is a deliberate act, so a
	# fleet can sit on last month's generation while the head advances every week. An
	# alarm reading the head then reports the newest build as though it were the
	# fleet, says everything is current, and stays green right through the expiry it
	# exists to catch. It is also written BEFORE verification, so a generation that
	# fails to boot would have advanced it too.
	#
	# Per generation, the value describes exactly the thing a tier can name.
	"${rbd[@]}" -p "$IMAGE_POOL" image-meta set "$IMAGE_NAME" "billet.runner_version.$gen" \
		"$RUNNER_VERSION"


	# The head keys stay as a record of the most recent build. Nothing reads them for
	# a verdict; they are there so `image-meta list` says what happened last.
	"${rbd[@]}" -p "$IMAGE_POOL" image-meta set "$IMAGE_NAME" billet.last_build_runner \
		"$RUNNER_VERSION"
	"${rbd[@]}" -p "$IMAGE_POOL" image-meta set "$IMAGE_NAME" billet.last_build_generation "$gen"

	echo
	echo "published $IMAGE_POOL/$IMAGE_NAME@$gen"
	echo
	echo "Put it in a tier:"
	echo
	echo "  - label: your-label"
	echo "    provider: firecracker"
	echo "    image: $IMAGE_NAME@$gen"
	echo
	echo "A generation is immutable: running jobs hold clones of it, and clone v2 lets"
	echo "this one be removed later while those clones keep reading it correctly."
}

main "$@"

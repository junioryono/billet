#!/usr/bin/env bash
#
# Check a built guest image before anybody publishes it.
#
# WHY THIS IS A GATE AND NOT A REPORT. An image that reaches a release is one every
# deployment pulls, and a bad one is not a local problem: it fans out to everybody
# on the next refresh, and the thing that would rebuild it is itself a guest
# booting the image. The cheapest moment to catch it is before the upload, so this
# runs between packing and publishing and its exit status decides whether the
# release happens.
#
# WHAT IT CAN AND CANNOT SEE. This inspects the filesystem: that the runner is
# installed and is the version the manifest claims, that Docker and the agent are
# there, that the units which have to start are enabled. It does NOT boot anything,
# so it cannot see an integration failure -- a kernel missing an option the
# userspace needs, systemd failing to bring the network up, Docker refusing to
# start. Booting is what `billet images verify` does, and the two are complementary
# rather than alternatives.
#
# It is worth having anyway because the failures it DOES catch are the silent ones:
# a build step that failed in a way `set -e` did not notice, a tarball that
# unpacked to the wrong place, an agent that was never installed. Those produce an
# image that boots perfectly and then does nothing, which is the hardest kind to
# diagnose from the outside.
set -euo pipefail

IMAGE="${1:-}"
MANIFEST="${2:-}"

# THE IMAGE'S MACHINE IS THE MACHINE CHECKING IT (ADR-022): this gate runs the image's
# binaries in a chroot, as the build ran GitHub's scripts, so what it expects is
# chosen from this host, here and together. TOOLCACHE_ARCH is what GitHub's toolcache
# names the machine, JAVA_ARCH what Temurin's packages do, GOROOT_SUFFIX what
# Configure-Toolset.ps1 ends a GOROOT_<major>_<minor> variable with, and ELF_MACHINE
# the e_machine of its binaries. check_image_machine holds the image to them.
GUEST_MACHINE=$(uname -m)
case "$GUEST_MACHINE" in
x86_64)
	TOOLSET_NAME=toolset-2404.json PLAN_NAME=plan.json TOOLCACHE_ARCH=x64
	JAVA_ARCH=amd64 GOROOT_SUFFIX=X64 ELF_MACHINE=62
	;;
aarch64)
	TOOLSET_NAME=toolset-2404-arm64.json PLAN_NAME=plan-arm64.json TOOLCACHE_ARCH=arm64
	JAVA_ARCH=arm64 GOROOT_SUFFIX=AARCH64 ELF_MACHINE=183
	;;
*)
	GUEST_MACHINE="" TOOLSET_NAME="" PLAN_NAME="" TOOLCACHE_ARCH="" JAVA_ARCH="" GOROOT_SUFFIX=""
	ELF_MACHINE=""
	;;
esac

# GITHUB'S DECLARATION IS WHAT THIS GATE CHECKS AGAINST, and it is the same file
# the build installs from. A gate holding its own copy of the expected contents
# is a second list to keep in step with the first, and the failure when they
# drift is a gate that passes an image missing exactly what it stopped checking.
TOOLSET_FILE="${TOOLSET_FILE:-$(cd "$(dirname "$0")/.." && pwd)/internal/runnerimages/$TOOLSET_NAME}"

# THE TEMPLATE'S PLAN FOR THIS MACHINE, which says what the image leaves out.
PLAN_FILE="${PLAN_FILE:-$(cd "$(dirname "$0")" && pwd)/runner-images/$PLAN_NAME}"

# THE TOOLS BILLET BAKES, IN ONE PLACE. This list was written out twice -- once
# for the structural loop and once for the coverage loop -- so adding a seventh
# installer meant remembering both, and forgetting one left the gate silently
# skipping exactly the tool that had just been added. That is the two-lists
# problem this whole file exists to avoid, reproduced inside it.
#
# NOT DERIVED FROM THE DECLARATION, deliberately: the declaration names tools
# billet does not install yet, and asserting those would fail every build for a
# gap that is documented rather than accidental. This is the installer's list.
#
# AN ARRAY, NOT A STRING. `for tool in $TOOLS` word-splits AND glob-expands, which
# is the defect this file just had: CodeQL's declared `*` iterated the working
# directory. No value here contains a glob character, and that is precisely the
# reasoning that made the other one safe until it was not.
#
# CODEQL IS NOT ONE OF THEM: its bundle is a component billet may not ship
# (#584), and check-guest-component.sh holds what a completed image carries of it.
TOOLCACHE_TOOLS=(node go Python PyPy Ruby)

# GITHUB'S ARM64 IMAGE HAS NO PyPy: its template has no such step and its toolset
# declares no version of it, which the coverage check below refuses to read as
# something to check.
if [ "$GUEST_MACHINE" = aarch64 ]; then
	TOOLCACHE_TOOLS=(node go Python Ruby)
fi

# THE SAME ALIAS MAP THE BUILD INSTALLS FROM.
#
# A mapped package must still be VERIFIED, not excused. If the build installed
# netcat-openbsd for a declared `netcat` and this gate went on looking for
# `netcat`, it would report a missing package on every correct image -- and the
# obvious fix for that noise is to drop the check, which is how a mapping quietly
# becomes an exemption.
APT_ALIASES="${APT_ALIASES:-$(cd "$(dirname "$0")/.." && pwd)/internal/runnerimages/apt-aliases.json}"

if [ -z "$IMAGE" ]; then
	echo "usage: check-guest-image.sh <rootfs.img> [manifest.json]" >&2
	exit 2
fi

if [ ! -r "$IMAGE" ]; then
	echo "cannot read $IMAGE" >&2
	exit 2
fi

if [ -z "$GUEST_MACHINE" ]; then
	echo "this host is $(uname -m), and billet builds guests for x86_64 and aarch64 only;" >&2
	echo "this gate runs the image's own binaries, so it runs on the image's machine" >&2
	exit 2
fi

if [ "$(id -u)" -ne 0 ]; then
	echo "this mounts a filesystem image; run it as root" >&2
	exit 2
fi

MNT=$(mktemp -d)
FAILED=0

# UNMOUNTED ON EVERY PATH. A loop mount left behind holds the image file open, and
# the next step in a build is usually the one that wants to upload or delete it.
cleanup() {
	# /proc AND /dev FIRST. They are mounted INSIDE the image's mountpoint, so
	# unmounting the image while they are still there fails with "target is busy"
	# and leaves them behind -- holding the image file open for whatever wants to
	# upload or delete it next.
	local sub
	for sub in proc dev tmp; do
		if mountpoint -q "$MNT/$sub" 2>/dev/null; then
			umount "$MNT/$sub" || umount -l "$MNT/$sub" || true
		fi
	done

	if mountpoint -q "$MNT" 2>/dev/null; then
		umount "$MNT" || umount -l "$MNT" || true
	fi

	rmdir "$MNT" 2>/dev/null || true
}

trap cleanup EXIT

# READ ONLY, because nothing here should be able to change the artifact it is
# checking -- and because a mount that replays a journal has modified the image,
# which changes the digest the manifest published.
mount -o ro,loop "$IMAGE" "$MNT"

# /proc IS REQUIRED BY THE THINGS THIS GATE EXECUTES, and that was measured rather
# than anticipated: without it `go env GOVERSION` reports "'go' binary is trimmed
# and GOROOT is not set" and the JDK's launcher fails to load libjli.so. Both
# locate their own installation through /proc/self/exe, so in a chroot without
# /proc neither can find files sitting correctly beside it.
#
# The first version of this gate had no /proc and reported every go entry and
# every JDK as broken on an image where all of them worked -- a gate that fails
# correct images is worse than no gate, because the fix people reach for is
# deleting the check.
#
# READ-ONLY AND NOSUID/NODEV/NOEXEC: this is the host's /proc, exposed only so a
# binary can read its own path. Nothing here should be able to write through it.
mount -o bind,ro,nosuid,nodev,noexec /proc "$MNT/proc"

# A MINIMAL /dev, the character devices a booted guest's devtmpfs gives every
# process: the .NET runtime aborts at startup without them, so pwsh and every
# dotnet tool read as broken in a chroot whose image left /dev empty (Ubuntu's
# cloud root filesystem does; debootstrap's used to carry these nodes). Its own
# tmpfs, never the builder's /dev, so nothing run here can reach a real disk.
mount -t tmpfs -o nosuid,noexec,mode=0755,size=64k billet-gate-dev "$MNT/dev"
while read -r node major minor; do
	mknod -m 0666 "$MNT/dev/$node" c "$major" "$minor"
done <<'NODES'
null 1 3
zero 1 5
full 1 7
random 1 8
urandom 1 9
tty 5 0
NODES
ln -s /proc/self/fd "$MNT/dev/fd"
ln -s /proc/self/fd/0 "$MNT/dev/stdin"
ln -s /proc/self/fd/1 "$MNT/dev/stdout"
ln -s /proc/self/fd/2 "$MNT/dev/stderr"
# READ-ONLY ONCE POPULATED, so nothing the gate runs is handed a directory to make
# a block device node in. What the gate executes is GitHub's build, run as root in
# the chroot as it always has been; this narrows what the gate adds, not that.
mount -o remount,ro "$MNT/dev"

# A WRITABLE SCRATCH /tmp, holding the HOME the toolchains run with: pwsh creates
# ~/.cache before it does anything else and dies on a read-only root's home. The
# image itself stays read-only; this tmpfs only covers its /tmp while the gate
# runs.
mount -t tmpfs -o nosuid,nodev,mode=1777,size=256m billet-gate-tmp "$MNT/tmp"
mkdir -m 0700 "$MNT/tmp/home"

fail() {
	echo "  FAIL  $*" >&2
	FAILED=1
}

# declared_packages_missing_from compares github's declaration against what dpkg
# reports, printing either the count that matched or the names that did not.
#
# A FUNCTION SO IT CAN BE TESTED. The rest of this script needs root and a mounted
# image, which is why none of it has unit tests; this comparison is the part most
# able to be silently wrong -- a grep that matched substrings, an empty install
# list read as "everything present", a declaration that parsed to nothing -- and
# all of that is testable with two strings.
#
# EXIT 0 with the count, 1 with the missing names, 2 when the declaration is
# empty. The third is not the same as the second: a toolset that parsed to nothing
# would make this gate pass an image carrying no packages at all, which is the
# vacuous-check failure this project keeps finding.
declared_packages_missing_from() {
	local toolset="$1" installed="$2"
	# ${APT_ALIASES:-} RATHER THAN $APT_ALIASES. Under `set -u` an unset variable
	# is fatal, and this function is deliberately callable on its own -- that is
	# what makes the comparison testable at all.
	local aliases="${3:-${APT_ALIASES:-}}"
	local missing="" declared=0 pkg

	# AN ABSENT ALIAS FILE IS AN EMPTY MAP, NOT A FAILURE. jq --slurpfile refuses a
	# missing path, so the file is read into a variable first and defaults to `{}`.
	# The mapping is a narrow exception list; a deployment without one is the
	# ordinary case rather than a broken one.
	local alias_json="{}"
	if [ -r "$aliases" ]; then
		alias_json=$(cat "$aliases")
	fi

	while IFS= read -r pkg; do
		[ -n "$pkg" ] || continue

		declared=$((declared + 1))

		# grep -qxF: EXACT, WHOLE LINE, LITERAL. Without -x, "ssh" matches the
		# line "sshpass" and the gate reports a package present that is not; -F
		# because a package name is not a pattern.
		#
		# AND ITS EXIT STATUS IS THREE-VALUED, NOT TWO. grep answers 0 for found,
		# 1 for not found, and ANYTHING ABOVE 1 for "I could not look" -- so
		# `if ! grep` folds a failure to run into a negative result, and the gate
		# reports a package absent when what actually happened is that the check
		# did not happen. That is the same collapse this project fixed in its
		# credential paths: could-not-tell is not the same answer as no.
		#
		# Whether it explains a run of this gate that failed once in CI and could
		# not be reproduced in 25 local runs is NOT established -- it is written
		# this way because the distinction is real, and a false "missing package"
		# is a build failure nobody can act on.
		# A HERE-STRING, NOT A PIPELINE, AND THIS IS THE MEASURED CAUSE OF THAT CI FAILURE.
		#
		# `grep -q` exits the moment it matches. Under `set -o pipefail` that makes
		# the PIPELINE's status the writer's, and a printf whose write has not
		# completed takes SIGPIPE and exits 141. Measured:
		#
		#   early match, pipefail -> 141
		#   late match            -> 0
		#   no match              -> 1
		#
		# So a package that IS installed could report 141, which the old
		# `if ! pipeline` read as "not found" and turned into a missing package --
		# rarely, because a short list usually completes its single write before
		# grep exits. That is a CI failure naming a package the image has, which
		# will not reproduce.
		#
		# The here-string removes the writer, so there is no process to signal. It
		# is the same fix, for the same reason, as the pypy checksum lookup in
		# install-toolcache.sh -- the second time this exact shape has cost a
		# debugging round here.
		local found=0
		grep -qxF "$pkg" <<<"$installed" || found=$?

		case "$found" in
			0) ;;
			1) missing="$missing $pkg" ;;
			*)
				echo "could not check whether $pkg is installed: grep exited $found" >&2

				return 2
				;;
		esac
	done <<EOF
$(jq -r --argjson alias "$alias_json" '
	[.apt.vital_packages[], .apt.common_packages[], .apt.cmd_packages[],
		(.clang.versions[]? | select(. != null and . != "") | "clang-" + .),
			(.gcc.versions[]?), (.gfortran.versions[]?),
			(.php.versions[]? | select(. != null and . != "") | "php" + . + "-cli"),
			(.postgresql.version | select(. != null and . != "") | "postgresql-client-" + .)]
	| map(select(. != null and . != ""))
	| map(
		$alias[.] as $entry
		| if $entry == null then .
		  # AN EMPTY install PRODUCES A BLANK EXPECTED NAME, which the loop then
		  # skips -- so the package vanishes from what this gate requires at the
		  # same moment it vanishes from what the build installs, and the image
		  # publishes without it. Erroring here makes the declaration empty, which
		  # the caller already treats as its own failure rather than a pass.
		  elif ($entry | type) != "object" or ($entry.install // "") == "" then
			error("alias maps to nothing usable")
		  else $entry.install
		  end)
	| reduce .[] as $p ([]; if index($p) then . else . + [$p] end)
	| .[]
' "$toolset" 2>/dev/null)
EOF

	if [ "$declared" -eq 0 ]; then
		return 2
	fi

	if [ -n "$missing" ]; then
		printf '%s\n' "${missing# }"

		return 1
	fi

	printf '%s\n' "$declared"
}

pass() { echo "  ok    $*"; }

# files_not_owned_by prints every path under a directory whose owner is not the
# given uid or whose group is not the given gid.
#
# EXIT 0 with nothing when every path belongs to them, 1 with the paths, 2 when
# find could not look: a home that could not be read is not one that passed.
files_not_owned_by() {
	local found status=0

	found=$(find "$1" \( ! -uid "$2" -o ! -gid "$3" \) -print) || status=$?

	if [ "$status" -ne 0 ]; then
		echo "could not list $1 (find exited $status)" >&2

		return 2
	fi

	if [ -n "$found" ]; then
		printf '%s\n' "$found"

		return 1
	fi
}

# check_runner_home passes or fails the gate on who owns the runner's home inside
# the image mounted at $1, given the runner account's uid and gid.
check_runner_home() {
	local root=$1 foreign status=0

	foreign=$(files_not_owned_by "$root/home/runner" "$2" "$3") || status=$?

	case "$status" in
		0) pass "everything under /home/runner belongs to the runner account" ;;
		1) fail "paths under /home/runner do not belong to the runner account, so a job
        may not be able to write there: $(awk -v m="$root" 'NR <= 20 { if (index($0, m) == 1) $0 = substr($0, length(m) + 1); printf "%s ", $0 }' <<<"$foreign")" ;;
		*) fail "could not check who owns /home/runner" ;;
	esac
}

# check_github_cli passes or fails the gate on the GitHub CLI in the image mounted
# at $1.
#
# CHECKED BY NAME BECAUSE THE PARITY CHECK CANNOT SEE IT. GitHub's image carries
# `gh`, and its toolset declaration does not name it: GitHub installs it with a
# script of its own. So an image without it passes every declared package, and a
# workflow step that calls `gh` fails with 127 at its first call. The steps that
# do are mostly the ones that run only after a merge, which is how a fleet image
# without it went unnoticed until a push to main (measured 2026-09-22).
check_github_cli() {
	if [ -x "$1/usr/bin/gh" ]; then
		pass "the GitHub CLI is installed"
	else
		fail "no GitHub CLI at /usr/bin/gh; GitHub's image carries it, and a workflow step
        that calls gh fails with 127"
	fi
}

# resolve_in_image prints where path, a path inside the image mounted at root, leads in
# the image: every component resolved there, an absolute link from the image's own /,
# and .. never above it, as the guest's kernel would resolve it. It fails on a link it
# cannot read and on a chain longer than the kernel follows.
resolve_in_image() {
	local root=$1 rest=$2 trace=${3:-} out="" comp link hops=0 missing=""

	while [ -n "$rest" ]; do
		rest=${rest#/}
		comp=${rest%%/*}
		if [ "$comp" = "$rest" ]; then
			rest=""
		else
			rest=${rest#*/}
		fi

		# NOTHING FOLLOWS A NAME THAT IS THERE AND IS NOT A DIRECTORY, as the kernel holds it:
		# "file/../helper" leads nowhere in a guest, whatever it leads to here.
		if [ -n "$out" ] && [ -e "$root$out" ] && [ ! -d "$root$out" ]; then
			return 1
		fi

		case "$comp" in
		"" | .) continue ;;
		..)
			# NOT PAST A NAME THAT IS NOT THERE, which the kernel refuses: one that a booted
			# guest's mounts make, a link among them, would lead it elsewhere.
			[ -z "$missing" ] || return 1
			out=${out%/*}
			continue
			;;
		esac

		# WITH trace, EVERY NAME RESOLVED THROUGH THAT EXISTS is printed, image root
		# included, before the answer on the last line: what could change where it leads.
		if [ -n "$trace" ] && { [ -e "$root$out/$comp" ] || [ -L "$root$out/$comp" ]; }; then
			printf '%s\n' "$root$out/$comp"
		fi
		if [ -L "$root$out/$comp" ]; then
			hops=$((hops + 1))
			[ "$hops" -le 40 ] || return 1
			link=$(readlink "$root$out/$comp" && printf x) || return 1
			link=${link%x}
			link=${link%$'\n'}
			[ -n "$link" ] || return 1
			case "$link" in
			*$'\n'*) return 1 ;;
			esac
			case "$link" in
			/*) out="" ;;
			esac
			rest="$link${rest:+/$rest}"
		else
			[ -e "$root$out/$comp" ] || missing=1
			out="$out/$comp"
		fi
	done

	printf '%s\n' "${out:-/}"
}

# check_browser_engine passes or fails the gate on whether the image carries the
# browser engine's unit and account (ADR-042, #1021).
#
# INSTALLED, AND STARTED ONLY BY THE AGENT. No browser may run in a golden, since a
# userspace random seed captured with it is every fork's (ADR-017), so nothing but the
# agent starts the engine: its unit is wanted by no target, here or by a link under
# /etc/systemd, and the engine refuses a start besides until the hold's barrier proof
# is there. It runs Chrome as an account of its own, which is not root (Chrome's
# sandbox is then its own) and cannot log in. Chrome itself is the licensed
# google-chrome component (#584), which only a deployment that accepts it installs.
check_browser_engine() {
	# THE OWNER OF EVERYTHING SYSTEMD RUNS AS ROOT IS ROOT, never whoever the image says
	# owns its own root; only a test of the gate, unprivileged, names another.
	local root=$1 owner=${2:-0} unit="$1/etc/systemd/system/billet-guest-browser.service" status=0 wanted account d
	local verdict offending link resolved suffix traced
	local -a traversed=()
	# mounted_on_route names the first place on a route (the names it was resolved through,
	# then where it ended, as resolve_in_image traces them) that a booted guest mounts over
	# the image and another account may write there (/dev/shm, /run/user, /tmp), and the
	# image cannot show: what an image passes there is not what a guest reads. A mask, a
	# route that ends at /dev/null, passes through /dev alone.
	mounted_on_route() {
		local route=$1 end=$2 name
		while IFS= read -r name; do
			name=${name#"$root"}
			case "$name" in
			/dev | /dev/null) [ "$end" = /dev/null ] && continue ;;
			/dev/* | /proc | /proc/* | /sys | /sys/* | /run | /run/* | /tmp | /tmp/* | /var/tmp | /var/tmp/*) ;;
			*) continue ;;
			esac
			printf '%s' "$name"
			return 0
		done <<<"$route"
		return 1
	}
	# EVERY NAME SYSTEMD OR UDEV PARSES AS A UNIT, A DROP-IN OR A RULE, one list for the
	# files found and the links followed alike.
	local -a suffixes=(service socket timer path target mount automount swap slice scope device conf rules link)
	local -a named=()
	for suffix in "${suffixes[@]}"; do
		[ "${#named[@]}" -eq 0 ] || named+=(-o)
		named+=(-name "*.$suffix")
	done
	local -a dirs=() linked=() files=()

	if [ ! -f "$unit" ] || [ -L "$unit" ] || ! grep -Fxq 'ExecStart=/usr/libexec/billet/billet guest browser serve' "$unit"; then
		fail "no billet-guest-browser.service of its own running billet guest browser serve; a guest
        asked for a browser could not start one"
		return 0
	fi

	# THE UNIT SAYS WHAT THE BUILD WRITES AND NOTHING ELSE: its two sections, the keys
	# the build gives each, each once and with the value the build gives it, and its one
	# command, in [Service], where systemd reads it. Anything more (a User=, a command
	# before or after, a root directory, a bind mount, an environment, an output to a
	# file, which systemd would open as root and could make the barrier's marker with,
	# an [Install]) could run something other than the engine, or start it. Keys are read
	# as systemd reads them, with space about the =, sections by their exact names,
	# comments skipped, and a line continued onto the next refused.
	if ! verdict=$(awk '
		/^[[:space:]]*([#;]|$)/ { next }
		/\\[[:space:]]*$/ { bad = "continued" }
		/^[[:space:]]*\[/ {
			section = $0
			sub(/^[[:space:]]+/, "", section)
			sub(/[[:space:]]+$/, "", section)
			if (section != "[Unit]" && section != "[Service]") bad = "section " section
			next
		}
		{
			key = $0
			sub(/^[[:space:]]+/, "", key)
			sub(/[[:space:]]*=.*$/, "", key)
			value = $0
			sub(/^[^=]*=[[:space:]]*/, "", value)
			sub(/[[:space:]]+$/, "", value)
			if (++count[section "/" key] > 1) { bad = "twice " key; next }
			if (section == "[Unit]" && key == "Description") next
			if (section == "[Service]" && ((key == "Type" && value == "exec") || (key == "Restart" && value == "no") ||
				(key == "StandardOutput" && value == "journal") || (key == "StandardError" && value == "journal") ||
				(key == "ExecStart" && value == "/usr/libexec/billet/billet guest browser serve"))) next
			bad = "key " key
		}
		END {
			if (bad != "") print bad
			else if (count["[Service]/ExecStart"] != 1) print "commands " count["[Service]/ExecStart"] + 0
			else if (count["[Service]/Type"] != 1 || count["[Service]/Restart"] != 1 ||
				count["[Service]/StandardOutput"] != 1 || count["[Service]/StandardError"] != 1) print "a key missing"
			else print "ok"
		}' "$unit"); then
		verdict="unreadable"
	fi

	if [ "$verdict" != ok ]; then
		fail "billet-guest-browser.service says more than the build writes ($verdict); it could run
        something other than the engine, or start it"
		return 0
	fi

	# NO ONE BUT ROOT MAY CHANGE IT, nor the directories it is opened through, the image's
	# own root among them, nor the program it runs as root and every directory that is
	# reached through, nor any directory systemd loads a unit from, where a drop-in could
	# be added after the gate read it; and none of them is a link the gate would follow
	# on the host.
	local -a guarded=("$unit" "$root/etc/systemd/system" "$root/etc/systemd" "$root/etc" "$root"
		"$root/usr/libexec/billet/billet" "$root/usr/libexec/billet" "$root/usr/libexec")
	for d in "$root/usr/local/lib/systemd/system" "$root/usr/local/lib/systemd" "$root/usr/local/lib" \
		"$root/usr/local" "$root/usr/lib/systemd/system" "$root/usr/lib/systemd" "$root/usr/lib" "$root/usr"; do
		{ [ -e "$d" ] || [ -L "$d" ]; } && guarded+=("$d")
	done
	if ! wanted=$(find "${guarded[@]}" -maxdepth 0 \
		\( -type l -o ! -uid "$owner" -o -perm -020 -o -perm -002 \) -print); then
		fail "could not read who may change billet-guest-browser.service"
		return 0
	fi

	if [ -n "$wanted" ]; then
		fail "billet-guest-browser.service may be changed by another account (${wanted//"$root"/})"
		return 0
	fi

	# EVERY PLACE A UNIT IS PULLED IN FROM: the administrator's, the local and the
	# vendor's, /lib's, and udev's rules, whose SYSTEMD_WANTS starts a unit; each resolved
	# in the image, never on the host, so /lib that is a link to /usr/lib is read once,
	# as where it leads. One absent is no place; one that cannot be resolved is an image
	# the gate cannot judge.
	for d in /etc/systemd /usr/local/lib/systemd /usr/lib/systemd /lib/systemd /etc/udev /usr/local/lib/udev \
		/usr/lib/udev /lib/udev; do
		if ! traced=$(resolve_in_image "$root" "$d" trace); then
			fail "could not resolve $d within the image"
			return 0
		fi
		resolved=${traced##*$'\n'}
		if offending=$(mounted_on_route "$traced" "$resolved"); then
			fail "$d leads through $offending, which a booted guest mounts and another account may write"
			return 0
		fi
		[ "$traced" = "$resolved" ] || while IFS= read -r link; do traversed+=("$link"); done <<<"${traced%$'\n'*}"
		[ -d "$root$resolved" ] && [ ! -L "$root$resolved" ] && dirs+=("$root$resolved")
	done

	# A LINK IS READ WHERE IT LEADS IN THE IMAGE, every component resolved there and
	# never on the host running the gate: a linked unit is read as a unit, a linked
	# directory (a .wants elsewhere) is searched as one, and a link that cannot be
	# resolved is an image the gate cannot judge. Nothing there starts nothing.
	# EVERY DIRECTORY A LINK LEADS TO IS SEARCHED TOO, its own links among what is
	# searched, each directory once.
	local i=0 seen=" "
	while [ "$i" -lt "${#dirs[@]}" ]; do
		d=${dirs[$i]}
		i=$((i + 1))
		case "$seen" in
		*" $d "*) continue ;;
		esac
		seen+="$d "
		# NO NAME HOLDING A NEWLINE, which every list here would split into two names, and
		# so read a different file from the one systemd reads.
		if ! wanted=$(find "$d" \( -name "*"$'\n'"*" -o -lname "*"$'\n'"*" \) -print -quit); then
			fail "could not read what systemd starts"
			return 0
		fi
		if [ -n "$wanted" ]; then
			fail "a name or a link's target under ${d#"$root"} holds a newline; the gate cannot read it as
        systemd does"
			return 0
		fi
		if ! wanted=$(find "$d" -type l -print); then
			fail "could not read what systemd starts"
			return 0
		fi
		while IFS= read -r link; do
			[ -n "$link" ] || continue
			if ! traced=$(resolve_in_image "$root" "${link#"$root"}" trace); then
				fail "could not resolve the link ${link#"$root"} within the image"
				return 0
			fi
			resolved=${traced##*$'\n'}
			if offending=$(mounted_on_route "$traced" "$resolved"); then
				fail "the link ${link#"$root"} leads through $offending, which a booted guest mounts and
        another account may write"
				return 0
			fi
			if [ "$traced" != "$resolved" ]; then
				while IFS= read -r d; do traversed+=("$d"); done <<<"${traced%$'\n'*}"
			fi
			# NO LINK LEADS TO THE ENGINE'S UNIT OR ITS DIRECTORY: one would load the unit under
			# another name, or make a .wants of the directory it lives in.
			case "$resolved" in
			/etc/systemd/system/billet-guest-browser.service | /etc/systemd/system)
				fail "the link ${link#"$root"} leads to the engine's unit, or to where it is; a golden
        could start a browser before its capture"
				return 0
				;;
			esac
			if [ -f "$root$resolved" ] && [ ! -L "$root$resolved" ]; then
				# PARSED ONLY UNDER A NAME SYSTEMD OR UDEV READS AS A UNIT OR A RULE: a link to
				# a helper program is no unit.
				for suffix in "${suffixes[@]}"; do
					case "${link##*/}" in
					*."$suffix")
						linked+=("$root$resolved")
						break
						;;
					esac
				done
			elif [ -d "$root$resolved" ] && [ ! -L "$root$resolved" ]; then
				dirs+=("$root$resolved")
			fi
		done <<<"$wanted"
	done

	# NOTHING THERE MAY BE CHANGED BUT BY ROOT: a .wants directory another account could
	# write is a unit enabled after the gate read it empty, and a unit or rule another
	# account could rewrite names the engine after it was read. Links are judged where
	# they lead, which is searched too.
	if ! wanted=$(find "${dirs[@]}" ${linked[@]+"${linked[@]}"} ! -type l \( ! -uid "$owner" -o -perm -020 -o \
		-perm -002 \) -print); then
		fail "could not read who may change what systemd starts"
		return 0
	fi

	# AND NOTHING A LINK IS RESOLVED THROUGH: every directory and link on the way to what it
	# leads to, and that, whatever its name, a helper program among them. Each is judged
	# alone, not what is under it.
	if [ -z "$wanted" ] && [ "${#traversed[@]}" -gt 0 ] &&
		! wanted=$(find "${traversed[@]}" -maxdepth 0 ! \( -path "$root/dev/null" -type c \) \( ! -uid "$owner" -o \
			\( ! -type l \( -perm -020 -o -perm -002 \) \) \) -print); then
		fail "could not read who may change what systemd starts"
		return 0
	fi

	if [ -n "$wanted" ]; then
		fail "what systemd starts may be changed by another account (${wanted//"$root"/})"
		return 0
	fi

	if ! wanted=$(find "${dirs[@]}" \( -path '*.wants/billet-guest-browser.service' -o \
		-path '*.requires/billet-guest-browser.service' -o -path '*.upholds/billet-guest-browser.service' \) -print); then
		fail "could not read what systemd starts"
		return 0
	fi

	if [ -n "$wanted" ]; then
		fail "billet-guest-browser.service is enabled at ${wanted#"$root"}; a golden would start a
        browser before its capture"
		return 0
	fi

	# NOTHING ELSE OF THE UNIT'S NAME: no drop-in that could change what it runs, its own
	# or one systemd applies to every unit its name begins with (service.d, billet-.service.d,
	# billet-guest-.service.d), no timer, path or socket of the same name that would start
	# it, and no link to it under another name, which systemd reads as an alias.
	if ! wanted=$(find "${dirs[@]}" \( -name 'billet-guest-browser*' -o -lname '*billet-guest-browser*' -o \
		-name 'service.d' -o -name 'billet-.service.d' -o -name 'billet-guest-.service.d' \) ! -path "$unit" -print); then
		fail "could not read what systemd starts"
		return 0
	fi

	if [ -n "$wanted" ]; then
		fail "something else is named for billet-guest-browser.service (${wanted//"$root"/}); a
        golden could start a browser before its capture"
		return 0
	fi

	# NO OTHER UNIT OR RULE NAMES THE ENGINE but to order itself against it: whatever else
	# names its unit (Wants, OnFailure, a timer's Unit, Also, udev's SYSTEMD_WANTS) or runs
	# billet's browser could start it. What is read is what systemd and udev parse, by
	# their files' suffixes, linked ones read where they lead, and each is read as they
	# read it: a CR or a NUL, which end a line for systemd and not for this reading, refuses
	# the image; a line continues only on an odd run of backslashes at its very end; every
	# physical line is judged, and so is every logical one, a continued line at a file's
	# end among them. A line fails the image if it names the unit, or both billet and a
	# browser, or a guest browser serving, unless all it does is order a unit After= or
	# Before= the engine. Only these literal words are read: a command spelled through a
	# link to the binary or C escapes is the marker's to refuse.
	if ! wanted=$(find "${dirs[@]}" -type f ! -path "$unit" \( "${named[@]}" \) -print); then
		fail "could not read the image's units"
		return 0
	fi
	while IFS= read -r d; do
		[ -n "$d" ] && files+=("$d")
	done <<<"$wanted"
	files+=(${linked[@]+"${linked[@]}"})

	# A CR OR A NUL, the engine's own unit among those read: a file that deleting both
	# changes holds one, and one that cannot be read refuses the image too.
	offending=""
	for d in "$unit" ${files[@]+"${files[@]}"}; do
		status=0
		LC_ALL=C tr -d '\000\r' <"$d" | cmp -s - "$d" || status=$?
		if [ "$status" -ne 0 ]; then
			offending+="$d "
		fi
	done
	if [ -n "$offending" ]; then
		fail "a unit or rule holds a CR or a NUL, which end a line where the gate's reading does not
        (${offending//"$root"/})"
		return 0
	fi

	offending=""
	if [ "${#files[@]}" -gt 0 ]; then
		if ! offending=$(awk '
			function names(text, low) {
				low = tolower(text)
				if (low ~ /^[[:space:]]*(after|before)[[:space:]]*=/) return 0
				return index(low, "billet-guest-browser") || (index(low, "billet") && index(low, "browser")) ||
					(index(low, "guest") && index(low, "browser") && index(low, "serve"))
			}
			function hit(f) { if (!(f in seen)) { seen[f] = 1; printf "%s ", f } }
			function flush() { if (pending != "" && names(pending)) hit(pendingFile); pending = "" }
			FNR == 1 { flush() }
			{
				l = $0
				# A COMMENT IS SKIPPED WHEREVER IT IS, a continuation going on past it, as
				# systemd skips it.
				if (l ~ /^[[:space:]]*[#;]/) next
				if (names(l)) hit(FILENAME)
				t = l
				n = 0
				while (sub(/\\$/, "", t)) n++
				pendingFile = FILENAME
				if (n % 2 == 1) { pending = pending t " "; next }
				pending = pending l
				flush()
			}
			END { flush() }' "${files[@]}"); then
			fail "could not read the image's units"
			return 0
		fi
	fi

	if [ -n "$offending" ]; then
		fail "another unit or rule names billet's browser (${offending//"$root"/}); a golden could
        start a browser before its capture"
		return 0
	fi

	# EXACTLY ONE ACCOUNT, with a uid and a gid the engine accepts (1 to 4294967294, no
	# leading zero), and a uid and a primary group no other account has, which would
	# reach its profile.
	if ! account=$(awk -F: '{ uids[$3 + 0]++; gids[$4 + 0]++ }
		$1 == "billet-browser" { n++; uid = $3; gid = $4; shell = $7 }
		END {
			if (n > 1) print "several"
			else if (n == 0) print ""
			else if (uid !~ /^[1-9][0-9]*$/ || gid !~ /^[1-9][0-9]*$/ || length(uid) > 10 || length(gid) > 10 ||
				uid + 0 > 4294967294 || gid + 0 > 4294967294) print "odd"
			else if (uids[uid + 0] > 1 || gids[gid + 0] > 1) print "shared"
			else print uid ":" shell
		}' "$root/etc/passwd"); then
		fail "could not read the image's accounts"
		return 0
	fi

	case "$account" in
	"" | several | odd | shared)
		fail "no billet-browser account, more than one, one that is root or whose uid or gid the
        engine refuses, or one whose uid another account shares; Chrome would run without a
        sandbox of its own"
		;;
	*:/usr/sbin/nologin | *:/sbin/nologin | *:/bin/false)
		pass "the browser engine is a unit only the agent starts, running Chrome as an account that
        is not root"
		;;
	*)
		fail "the billet-browser account can log in"
		;;
	esac
}

# check_filesystem_ready passes or fails the gate on whether the image's ext4 can
# be grown at launch without a check first.
#
# A NODE GROWS EVERY CLONE WITH resize2fs BEFORE BOOT, and resize2fs refuses a
# filesystem that is not clean or whose last check is older than its last mount
# ("Please run 'e2fsck -f' first"). The build mounted the image one second after
# mkfs had stamped the check time, and that generation failed every launch on the
# fleet for 90 minutes (2026-09-26) while `images verify`, which does not grow the
# disk, passed it. Every earlier image had mounted within the same second.
check_filesystem_ready() {
	local sb state mounted checked

	if ! sb=$(dumpe2fs -h "$1" 2>/dev/null); then
		fail "could not read the image's ext4 superblock, so nothing says a node can grow it"
		return
	fi

	state=$(sed -n 's/^Filesystem state: *//p' <<<"$sb")
	mounted=$(date -d "$(sed -n 's/^Last mount time: *//p' <<<"$sb")" +%s 2>/dev/null || echo 0)
	checked=$(date -d "$(sed -n 's/^Last checked: *//p' <<<"$sb")" +%s 2>/dev/null || echo 0)

	if [ "$state" != clean ]; then
		fail "the image's filesystem state is '$state', not clean; resize2fs will refuse to grow it at launch"
	elif [ "$checked" -lt "$mounted" ]; then
		fail "the image's filesystem was last checked before it was last mounted; resize2fs will demand e2fsck -f at every launch (run e2fsck -f on the image after the build unmounts it)"
	else
		pass "filesystem clean and checked after its last mount, so a node can grow it"
	fi
}

# ELF_BINARIES are the image's binaries that have to be this machine's, one from each
# place the build gets them: Ubuntu's base, billet's own build and the runner's
# tarball. An image built with one of them from the other machine boots, and then
# fails when the agent execs it, inside a guest nobody has a console for.
ELF_BINARIES=(/usr/bin/env /usr/libexec/billet/billet /home/runner/runner/bin/Runner.Listener)

# check_image_machine passes or fails the gate on the image mounted at $1 being of
# this machine: the manifest, when one is named, says so, and each of ELF_BINARIES is:
# a 64-bit little-endian ELF, which both machines' are, whose e_machine at offset 18 is
# this machine's. Two bytes alone would pass a file that is no binary at all.
check_image_machine() {
	local path resolved said status header

	if [ -n "$MANIFEST" ]; then
		status=0
		said=$(jq -r '.arch' "$MANIFEST") || status=$?
		if [ "$status" -ne 0 ]; then
			fail "could not read the architecture the manifest declares (status $status)"
		elif [ "$said" != "$GUEST_MACHINE" ]; then
			fail "the manifest says this image is $said, and it was built and checked on $GUEST_MACHINE;
        a node chooses the manifest named for its machine and refuses another's"
		fi
	fi

	for path in "${ELF_BINARIES[@]}"; do
		status=0
		resolved=$(image_resolve "$1" "$path") || status=$?
		if [ "$status" -ne 0 ] || [ ! -f "$1$resolved" ]; then
			fail "$path is not a file in the image, so nothing says it is $GUEST_MACHINE's"
			continue
		fi
		status=0
		header=$(od -An -tx1 -N6 "$1$resolved") && said=$(od -An -tu2 -j18 -N2 "$1$resolved") || status=$?
		if [ "$status" -ne 0 ]; then
			fail "could not read $path to tell which machine it runs on (status $status)"
			continue
		fi
		header=${header//[[:space:]]/}
		said=${said//[[:space:]]/}
		if [ "$header" != 7f454c460201 ]; then
			fail "$path is not a 64-bit little-endian ELF (it begins ${header:-with nothing}), so nothing says it is $GUEST_MACHINE's"
		elif [ "$said" != "$ELF_MACHINE" ]; then
			fail "$path has e_machine ${said:-nothing}, and this image is $GUEST_MACHINE's ($ELF_MACHINE);
        a job on it would fail when the agent execs that binary"
		else
			pass "$path is $GUEST_MACHINE's"
		fi
	done
}

# THE COMPONENTS BILLET MAY NOT SHIP (#584): the Android SDK, the CodeQL bundle,
# Firefox, Google Chrome and Microsoft Edge, whose licenses forbid billet
# redistributing them. check-guest-component.sh holds the one list of what each
# leaves in an image; the build's trial completion asks it whether a completed copy
# carries each one, and this gate whether the image to publish carries none.
GATE_DIR=$(cd "$(dirname "$0")" && pwd)

# check_components_left_out passes or fails the gate on the image mounted at $1
# carrying any part of a component billet may not ship.
check_components_left_out() {
	local names name status=0

	names=$("$GATE_DIR/check-guest-component.sh" names) || status=$?
	if [ "$status" -ne 0 ] || [ -z "$names" ]; then
		fail "could not list the components billet may not ship (status $status)"
		return
	fi

	while IFS= read -r name; do
		status=0
		"$GATE_DIR/check-guest-component.sh" absent "$name" "$1" || status=$?
		case "$status" in
		0) ;;
		1) fail "the image carries part of $name, which billet may not redistribute (#584)" ;;
		*) fail "could not ask whether the image carries $name (status $status)" ;;
		esac
	done <<<"$names"
}

# COMPLETER_FILES is the image's completer as build-guest-image.sh installs it: its
# runner, the job environment's one writer and its reader, the toolset, and
# GitHub's installers, helpers and tests for each component. COMPLETER_EXECUTED
# is what of it is executed rather than read or sourced, which must be executable;
# GitHub's other helpers are sourced and are ordinary files in the template.
COMPLETER_FILES=(
	run write-image-env.sh pam-environment.awk installers/toolset.json
	scripts/build/install-android-sdk.sh scripts/build/install-codeql-bundle.sh
	scripts/build/install-firefox.sh scripts/build/install-google-chrome.sh
	scripts/build/install-microsoft-edge.sh
	scripts/build/install-claude-code.sh scripts/build/install-codex.sh
	installers/claude-code.pin installers/codex.pin
	scripts/helpers/install.sh scripts/helpers/etc-environment.sh scripts/helpers/os.sh
	scripts/helpers/invoke-tests.sh scripts/helpers/Common.Helpers.psm1
	scripts/tests/Helpers.psm1 scripts/tests/Android.Tests.ps1
	scripts/tests/Browsers.Tests.ps1 scripts/tests/Toolset.Tests.ps1
)
COMPLETER_EXECUTED=(
	run write-image-env.sh
	scripts/build/install-android-sdk.sh scripts/build/install-codeql-bundle.sh
	scripts/build/install-firefox.sh scripts/build/install-google-chrome.sh
	scripts/build/install-microsoft-edge.sh scripts/helpers/invoke-tests.sh
	scripts/build/install-claude-code.sh scripts/build/install-codex.sh
)

# check_completer passes or fails the gate on the image mounted at $1 carrying the
# completer a deployment runs to install what the image left out: every file, the
# runner and every script it executes executable, and GitHub's test runner reading
# the tests beside it rather than the build's edited copies.
check_completer() {
	local completer="$1/opt/billet/complete" missing=() file status=0

	for file in "${COMPLETER_FILES[@]}"; do
		[ -f "$completer/$file" ] && [ -s "$completer/$file" ] || missing+=("$file")
	done
	for file in "${COMPLETER_EXECUTED[@]}"; do
		[ ! -f "$completer/$file" ] || [ -x "$completer/$file" ] || missing+=("$file (executable)")
	done
	if [ "${#missing[@]}" -gt 0 ]; then
		fail "the completer at /opt/billet/complete lacks ${missing[*]}, so no deployment can install what this image leaves out"
		return
	fi

	grep -qF '$testPath = Join-Path $PSScriptRoot "${TestFile}.Tests.ps1"' \
		"$completer/scripts/tests/Helpers.psm1" || status=$?
	case "$status" in
	0) pass "the completer is installed, with GitHub's tests read from beside it" ;;
	1) fail "the completer's Helpers.psm1 still reads the tests from /imagegeneration, where the build skipped them" ;;
	*) fail "could not read the completer's Helpers.psm1 (status $status)" ;;
	esac
}

# check_image_notices passes or fails the gate on the image mounted at $1 carrying,
# for each tool installed outside apt whose license asks for its text with every
# copy, that text, and /opt/billet/IMAGE_NOTICES naming where it is (#584): the
# GitHub Copilot CLI, the agentic workflow firewall bundle, Miniconda and Packer,
# each wherever the template put it.
#
# EVERY PATH IS THE IMAGE'S, resolved inside it: a symlink in the image names a
# path in the image, so a host glob or test would look on this machine instead.
# A tool ships if anything is at its path, a link included, and a license counts
# only as a non-empty regular file. A lookup that cannot tell fails the gate,
# never reads as a tool that is not there.
check_image_notices() {
	local found text notices want=() missing=() status=0

	image_text_file "$1" /opt/billet/IMAGE_NOTICES || status=$?
	case "$status" in
	0) notices=$(image_resolve "$1" /opt/billet/IMAGE_NOTICES) || status=$? ;;
	1)
		fail "the image has no /opt/billet/IMAGE_NOTICES, so it ships tools whose licenses ask for their text without saying where it is"
		return
		;;
	esac
	if [ "$status" -ne 0 ]; then
		fail "could not inspect /opt/billet/IMAGE_NOTICES (status $status)"
		return
	fi
	found=$(tool_licenses "$1" /opt/hostedtoolcache/copilot-cli bin/copilot LICENSE.md &&
		tool_licenses "$1" /opt/hostedtoolcache/agentic-workflow-firewall-js awf-bundle.js LICENSE &&
		tool_license "$1" /usr/share/miniconda /usr/share/miniconda/LICENSE.txt &&
		tool_license "$1" /usr/local/bin/packer /usr/local/bin/LICENSE.txt) || status=$?
	if [ "$status" -ne 0 ]; then
		fail "could not tell which tools the image carries that ask for their license (status $status)"
		return
	fi
	while IFS= read -r text; do
		if [ -n "$text" ]; then
			want+=("$text")
		fi
	done <<<"$found"

	for text in ${want[@]+"${want[@]}"}; do
		status=0
		image_text_file "$1" "$text" || status=$?
		case "$status" in
		0) ;;
		1)
			missing+=("$text")
			continue
			;;
		*)
			fail "could not inspect $text in the image (status $status)"
			return
			;;
		esac
		status=0
		grep -qxF "  Text: $text" "$1$notices" || status=$?
		case "$status" in
		0) ;;
		1) missing+=("$text (not named in IMAGE_NOTICES)") ;;
		*)
			fail "could not read /opt/billet/IMAGE_NOTICES (status $status)"
			return
			;;
		esac
	done
	if [ "${#missing[@]}" -gt 0 ]; then
		fail "the image ships tools without the license text their licenses ask for: ${missing[*]}"
		return
	fi
	pass "the image carries the license of each tool installed outside apt that asks for it (${#want[@]}), and IMAGE_NOTICES names each"
}

# tool_licenses prints, for each FAMILY/<version>/<arch> in the image at ROOT that
# holds TOOL, the path of the LICENSE beside it, and fails 2 when a lookup cannot
# tell. The template's <arch>.complete markers are files, and hold nothing.
tool_licenses() {
	local versions arches version arch status=0

	versions=$(image_entries "$1" "$2") || status=$?
	case "$status" in
	0) ;;
	1) return 0 ;;
	*) return 2 ;;
	esac
	while IFS= read -r version; do
		[ -n "$version" ] || continue
		status=0
		arches=$(image_entries "$1" "$2/$version") || status=$?
		case "$status" in
		0) ;;
		1) continue ;;
		*) return 2 ;;
		esac
		while IFS= read -r arch; do
			[ -n "$arch" ] || continue
			status=0
			image_present "$1" "$2/$version/$arch/$3" || status=$?
			case "$status" in
			0) printf '%s\n' "$2/$version/$arch/$4" ;;
			1) ;;
			*) return 2 ;;
			esac
		done <<<"$arches"
	done <<<"$versions"
}

# tool_license prints LICENSE when anything is at TOOL in the image at ROOT, and
# fails 2 when the lookup cannot tell.
tool_license() {
	local status=0
	image_present "$1" "$2" || status=$?
	case "$status" in
	0) printf '%s\n' "$3" ;;
	1) ;;
	*) return 2 ;;
	esac
}

# image_entries prints the name of each entry of DIR, resolved inside the image
# mounted at ROOT, one per line. It fails 1 when the image has no such directory,
# and 2 when it cannot tell.
#
# LISTED BY ls, WHOSE STATUS SAYS WHETHER THE DIRECTORY WAS READ: a glob over a
# directory that cannot be read expands to nothing, which would read as empty.
image_entries() {
	local resolved status=0
	resolved=$(image_resolve "$1" "$2") || status=$?
	case "$status" in
	0) ;;
	1) return 1 ;;
	*) return 2 ;;
	esac
	[ -d "$1$resolved" ] || return 1
	# GNU ls quotes names as QUOTING_STYLE says even into a pipe.
	QUOTING_STYLE=literal ls -1A -- "$1$resolved" || return 2
}

# image_present succeeds when anything, a symlink included, is at PATH inside the
# image mounted at ROOT, its directory resolved inside the image. It fails 1 when
# nothing is, and 2 when it cannot tell.
image_present() {
	local parent status=0
	parent=$(image_resolve "$1" "${2%/*}") || status=$?
	case "$status" in
	0) ;;
	1) return 1 ;;
	*) return 2 ;;
	esac
	[ -e "$1$parent/${2##*/}" ] || [ -L "$1$parent/${2##*/}" ]
}

# image_text_file succeeds when PATH, resolved inside the image mounted at ROOT, is
# a non-empty regular file. It fails 1 when it is not, and 2 when it cannot tell.
image_text_file() {
	local resolved status=0
	resolved=$(image_resolve "$1" "$2") || status=$?
	case "$status" in
	0) ;;
	1) return 1 ;;
	*) return 2 ;;
	esac
	[ -f "$1$resolved" ] && [ ! -L "$1$resolved" ] && [ -s "$1$resolved" ]
}

# SOURCES_HEADER is the first line of /opt/billet/IMAGE_SOURCES.tsv, which
# scripts/runner-images/source-manifest.py writes.
SOURCES_HEADER=$'package\tarchitecture\tversion\tsource\tsource_version\torigin\tlicense'

# check_image_sources passes or fails the gate on the image mounted at $1 carrying
# /opt/billet/IMAGE_SOURCES.tsv, the source manifest of what it installed with
# apt (#584), with one well-formed row for exactly each package dpkg records as
# installed, at the version installed and built from the source dpkg names: a
# manifest that misses a package, or names one the image no longer has, does not
# describe what is published. A package dpkg did not finish installing or
# removing fails the gate whatever the manifest says. When SOURCES_EXPORT names a
# file, it must be this manifest byte for byte: it is the copy the release
# carries. The pass line counts the packages under a GNU license, and how many of
# those apt could fetch from no source the image still names, which is what a
# release has to carry the source of itself.
check_image_sources() {
	local sources records installed listed unfinished malformed status=0 gnu unfetchable from

	image_text_file "$1" /opt/billet/IMAGE_SOURCES.tsv || status=$?
	case "$status" in
	0) sources=$1$(image_resolve "$1" /opt/billet/IMAGE_SOURCES.tsv) || status=$? ;;
	1)
		fail "the image has no /opt/billet/IMAGE_SOURCES.tsv, so a release would not say what source it must carry"
		return
		;;
	esac
	if [ "$status" -ne 0 ]; then
		fail "could not inspect /opt/billet/IMAGE_SOURCES.tsv (status $status)"
		return
	fi
	if ! image_text_file "$1" /var/lib/dpkg/status; then
		fail "could not read the image's dpkg status, so its source manifest cannot be checked"
		return
	fi
	if [ -n "${SOURCES_EXPORT:-}" ] && ! cmp -s "$sources" "$SOURCES_EXPORT"; then
		fail "$SOURCES_EXPORT, which the release carries, is not the image's /opt/billet/IMAGE_SOURCES.tsv"
		return
	fi

	if [ "$(head -n 1 "$sources")" != "$SOURCES_HEADER" ]; then
		fail "/opt/billet/IMAGE_SOURCES.tsv does not begin with its header ($SOURCES_HEADER)"
		return
	fi
	malformed=$(awk -F '\t' 'NR > 1 && (NF != 7 || $1 == "" || $2 == "" || $3 == "" || $4 == "" || $5 == "" || $6 == "" ||
		($7 != "gnu" && $7 != "other" && $7 != "unclassified")) { print NR }' "$sources") || status=$?
	if [ "$status" -ne 0 ]; then
		fail "could not read /opt/billet/IMAGE_SOURCES.tsv (status $status)"
		return
	fi
	if [ -n "$malformed" ]; then
		fail "/opt/billet/IMAGE_SOURCES.tsv has malformed rows (lines $(tr '\n' ' ' <<<"$malformed"))"
		return
	fi

	# WHAT dpkg RECORDS, read from the image's own status file as dpkg reads it,
	# so the comparison needs no dpkg on the machine running the gate: a field's
	# name in any case and with space before its colon, a continuation line part
	# of the field above it, and the value with the space around it trimmed. A
	# package's source is its Source field, `name` or `name (version)`, defaulting
	# to the package and its version. A record with no package or status is `?`;
	# one dpkg did not finish is `!`.
	records=$(awk 'BEGIN { RS = ""; FS = "\n" }
		{
			split("", f)
			k = ""
			for (i = 1; i <= NF; i++) {
				if ($i ~ /^[[:space:]]/) {
					if (k != "") f[k] = f[k] " " $i
					continue
				}
				n = index($i, ":")
				if (n == 0) {
					k = ""
					continue
				}
				k = substr($i, 1, n - 1)
				gsub(/[[:space:]]+$/, "", k)
				k = tolower(k)
				f[k] = substr($i, n + 1)
			}
			for (k in f) gsub(/^[[:space:]]+|[[:space:]]+$/, "", f[k])
			if (f["package"] == "" || f["status"] == "") { print "?\trecord " NR; next }
			split(f["status"], st, /[ \t]+/)
			if (st[3] == "not-installed" || st[3] == "config-files") next
			if (st[2] != "ok" || st[3] != "installed") { print "!\t" f["package"] " (" f["status"] ")"; next }
			src = f["source"]
			sv = f["version"]
			if (src == "") src = f["package"]
			else if (match(src, /\(.*\)/)) {
				sv = substr(src, RSTART + 1, RLENGTH - 2)
				src = substr(src, 1, RSTART - 1)
				gsub(/[ \t]+$/, "", src)
			}
			print f["package"] "\t" f["architecture"] "\t" f["version"] "\t" src "\t" sv
		}' "$1$(image_resolve "$1" /var/lib/dpkg/status)") || status=$?
	if [ "$status" -ne 0 ] || [ -z "$records" ]; then
		fail "could not list what the image installed with apt (status $status)"
		return
	fi
	unfinished=$(awk -F '\t' '$1 == "?" || $1 == "!" { print $2 }' <<<"$records")
	if [ -n "$unfinished" ]; then
		fail "the image's dpkg status has records it cannot publish: $(tr '\n' ';' <<<"$unfinished")"
		return
	fi
	installed=$(LC_ALL=C sort <<<"$records")
	listed=$(awk -F '\t' 'NR > 1 { print $1 "\t" $2 "\t" $3 "\t" $4 "\t" $5 }' "$sources" | LC_ALL=C sort) || status=$?
	if [ "$status" -ne 0 ]; then
		fail "could not read /opt/billet/IMAGE_SOURCES.tsv (status $status)"
		return
	fi
	if [ "$installed" != "$listed" ]; then
		fail "/opt/billet/IMAGE_SOURCES.tsv does not list exactly what dpkg installed: $(
			diff <(printf '%s\n' "$installed") <(printf '%s\n' "$listed") | grep -E '^[<>]' | head -n 5 | tr '\n\t' '; ' || true)"
		return
	fi

	gnu=$(awk -F '\t' 'NR > 1 && $7 == "gnu"' "$sources" | wc -l | tr -d ' ')
	unfetchable=$(awk -F '\t' 'NR > 1 && $7 == "gnu" && $6 == "none"' "$sources" | wc -l | tr -d ' ')
	# THE SOURCES OF THOSE, by name and version, which is what a release would
	# have to carry itself.
	from=$(awk -F '\t' 'NR > 1 && $7 == "gnu" && $6 == "none" { print $4 " " $5 }' "$sources" |
		LC_ALL=C sort -u | paste -sd ',' - | sed 's/,/, /g')
	pass "/opt/billet/IMAGE_SOURCES.tsv lists every package dpkg installed ($(wc -l <<<"$installed" | tr -d ' ')), $gnu under a GNU license, $unfetchable of those from no source apt still names${from:+ (built from $from)}"
}

# check_manifest_components passes or fails the gate on the manifest declaring
# exactly the components the image leaves out, each with the space it needs, under
# the completion contract the image's completer speaks: a node completes only what
# the manifest declares, and grows the image by what it says.
check_manifest_components() {
	[ -n "$MANIFEST" ] && [ -r "$MANIFEST" ] || return 0

	local declared want status=0
	want=$("$GATE_DIR/check-guest-component.sh" offered "$PLAN_FILE" | sort | tr '\n' ' ') || status=$?
	declared=$(jq -r '[(.components // [])[] | .name] | sort | .[]' "$MANIFEST" | tr '\n' ' ') || status=$?
	if [ "$status" -ne 0 ]; then
		fail "could not read the components the manifest declares (status $status)"
		return
	fi
	if [ "$declared" != "$want" ]; then
		fail "the manifest declares the components [${declared% }] and the image leaves out [${want% }]; a node completes only what the manifest declares"
		return
	fi
	if ! jq -e '.schema == 3 and .completion_contract == "1" and
		all(.components[]; (.space | type) == "number" and .space > 0 and .space == (.space | floor))' \
		"$MANIFEST" >/dev/null; then
		fail "the manifest does not declare its components under schema 3 and completion contract 1, each with a positive whole space"
		return
	fi
	pass "the manifest declares every component the image leaves out, with the space each needs"
}

# HOSTED_TOOLS are the commands GitHub's image installs with scripts of its own,
# outside the declaration the parity check below reads, so only a list of paths
# can notice one missing.
HOSTED_TOOLS=(
	/usr/bin/yq /usr/bin/kubectl /usr/local/bin/kind /usr/local/bin/minikube
	/usr/local/bin/helm /usr/local/bin/kustomize /usr/bin/git-lfs /usr/local/bin/ninja
	/usr/local/bin/aws /usr/local/bin/sam /usr/local/bin/session-manager-plugin
	/usr/bin/docker-credential-ecr-login /usr/bin/composer /usr/local/bin/phpunit
	/usr/local/bin/bazel /usr/local/bin/bazelisk /usr/bin/podman /usr/bin/buildah
	/usr/bin/skopeo /usr/bin/git-ftp /usr/bin/mysql /usr/sbin/mysqld /usr/sbin/apache2
	/usr/sbin/nginx /usr/bin/az /usr/bin/gcloud /usr/bin/bc /usr/bin/go /usr/bin/gofmt
	/usr/bin/envsubst /usr/bin/add-apt-repository /usr/bin/lsb_release /usr/bin/uuidgen
	/usr/bin/gawk /usr/bin/column /usr/bin/lsof /usr/bin/strace
)

# image_resolve prints path as the image at $1 resolves it, following every
# symlink along the way inside the image. The AWS CLI's links are absolute, and
# resolved against the machine running this gate they would find the host's
# tools, or miss the image's. It fails 1 when a directory on the way is not in
# the image, and 2 when it cannot tell: a link it cannot read, or too many.
image_resolve() {
	local root="$1" rest="${2#/}" out="" part target hops=0

	while [ -n "$rest" ]; do
		part="${rest%%/*}"

		if [ "$part" = "$rest" ]; then
			rest=""
		else
			rest="${rest#*/}"
		fi

		case "$part" in
			"" | .) continue ;;
			..) out="${out%/*}"; continue ;;
		esac

		if [ -L "$root$out/$part" ]; then
			hops=$((hops + 1))
			[ "$hops" -le 40 ] || return 2
			# A LINK THAT CANNOT BE READ RESOLVES NOWHERE: an empty target would
			# drop this component and resolve a different path.
			target=$(readlink "$root$out/$part") || return 2
			[ -n "$target" ] || return 2
			case "$target" in /*) out="" ;; esac
			rest="${target#/}${rest:+/$rest}"
		else
			out="$out/$part"

			# A COMPONENT WITH MORE AFTER IT MUST BE A DIRECTORY THAT EXISTS, or
			# `/missing/../usr/bin/x` would resolve here and fail when executed.
			if [ -n "$rest" ] && [ ! -d "$root$out" ]; then
				return 1
			fi
		fi
	done

	printf '%s' "${out:-/}"
}

# image_executable reports whether path is an executable file inside the image.
image_executable() {
	local resolved
	resolved=$(image_resolve "$1" "$2") || return 1
	[ -f "$1$resolved" ] && [ -x "$1$resolved" ]
}

# check_hosted_tools passes or fails the gate on everything GitHub's image
# installs outside its declaration: each command in HOSTED_TOOLS, the PostgreSQL
# server, the action archive cache and the variable that points the runner at
# it, Bazel's fallback pin, and the gh-aw entries in the toolcache.
check_hosted_tools() {
	local missing=() tool match env="$1/etc/billet-image-env"

	for tool in "${HOSTED_TOOLS[@]}"; do
		image_executable "$1" "$tool" || missing+=("$tool")
	done

	match=$(compgen -G "$1/usr/lib/postgresql/*/bin/postgres" | head -n 1 || true)
	if [ -z "$match" ] || ! image_executable "$1" "${match#"$1"}"; then
		missing+=("the PostgreSQL server (postgres)")
	fi

	local archive
	archive=$(find "$1/opt/actionarchivecache" -type f -size +0 -print -quit 2>/dev/null || true)
	[ -n "$archive" ] || missing+=("the action archive cache (no archive under /opt/actionarchivecache)")
	grep -qx 'ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE=/opt/actionarchivecache' "$env" 2>/dev/null ||
		missing+=("ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE in /etc/billet-image-env")
	# silent: WITH NO VERSION IS WHAT GitHub's install-bazel.sh WRITES: it reads the
	# version from a `bazel --version` line Bazel 9 no longer prints. The gate
	# holds the variable GitHub sets, not a value GitHub's image does not carry.
	grep -q '^USE_BAZEL_FALLBACK_VERSION=silent:' "$env" 2>/dev/null ||
		missing+=("USE_BAZEL_FALLBACK_VERSION in /etc/billet-image-env")
	grep -qx 'AZURE_EXTENSION_DIR=/opt/az/azcliextensions' "$env" 2>/dev/null ||
		missing+=("AZURE_EXTENSION_DIR in /etc/billet-image-env")
	grep -q "^GOROOT_[0-9]*_[0-9]*_$GOROOT_SUFFIX=/opt/hostedtoolcache/go/" "$env" 2>/dev/null ||
		missing+=("GOROOT_<major>_<minor>_$GOROOT_SUFFIX in /etc/billet-image-env")

	# A TOOLCACHE ENTRY COUNTS ONLY WITH ITS .complete MARKER, which is what
	# @actions/tool-cache looks for; a payload without one is invisible to it.
	#
	# x64 ON EVERY MACHINE: the bundle is JavaScript, and GitHub's install-awf.sh
	# names that one directory for it whatever it runs on.
	local tc="$1/opt/hostedtoolcache" found=0 entry
	for entry in "$tc"/agentic-workflow-firewall-js/*/x64/awf-bundle.js; do
		[ -f "$entry" ] && [ -s "$entry" ] && [ -f "${entry%/x64/awf-bundle.js}/x64.complete" ] && found=1
	done
	[ "$found" -eq 1 ] || missing+=("the gh-aw firewall bundle in the toolcache")

	found=0
	for entry in "$tc"/copilot-cli/*/*/bin/copilot; do
		local arch_dir="${entry%/bin/copilot}"
		image_executable "$1" "${entry#"$1"}" && [ -f "$arch_dir.complete" ] && found=1
	done
	[ "$found" -eq 1 ] || missing+=("the Copilot CLI in the toolcache")

	if [ "${#missing[@]}" -gt 0 ]; then
		fail "GitHub's image carries these and this one does not: ${missing[*]}"
		return
	fi

	pass "everything GitHub installs outside its declaration is here (${#HOSTED_TOOLS[@]} commands and more)"
}

# toolset_query reads one expectation set out of the pinned declaration, and
# treats a parser failure as a failure rather than as an empty expectation.
#
# A GATE THAT SWALLOWS jq PASSES ON NOTHING. Every one of these reads used
# `2>/dev/null || true`, so a malformed declaration, a renamed key or a jq that
# is not installed produced an empty string, the loop below it iterated zero
# times, and the gate reported success for an image it had not looked at. That
# is the whole failure mode this script exists to prevent, arrived at from the
# other side. An empty RESULT is still allowed -- a section may legitimately
# declare nothing -- but an empty result because the question could not be asked
# is not.
toolset_query() {
	local out status=0

	out=$(jq -r "$1" "$TOOLSET_FILE") || status=$?

	if [ "$status" -ne 0 ]; then
		echo "could not read $2 out of $TOOLSET_FILE (jq exited $status); every check" \
			"that reads it would otherwise pass against an empty expectation" >&2
		exit 1
	fi

	printf '%s' "$out"
}

# --- the runner ------------------------------------------------------------

RUNNER_DIR="$MNT/home/runner/runner"
RUNNER_WORK="$RUNNER_DIR/_work"

if [ -x "$RUNNER_DIR/run.sh" ]; then
	pass "the actions runner is installed"
else
	fail "no runner at /home/runner/runner/run.sh; every job would fail to start"
fi

if [ -x "$RUNNER_DIR/billet-runner-service" ] &&
	grep -Fq '100 | 101 | 102 | 103 | 104 | 105' "$RUNNER_DIR/billet-runner-service"; then
	pass "the runner service preserves authoritative one-job results"
else
	fail "the runner service wrapper is absent or masks the one-job result codes"
fi

runner_ids=$(awk -F: '$1 == "runner" {print $3 ":" $4}' "$MNT/etc/passwd")
work_ids=""
if [ -d "$RUNNER_WORK" ]; then
	work_ids=$(stat -c '%u:%g' "$RUNNER_WORK")
fi
if [ -n "$runner_ids" ] && [ "$work_ids" = "$runner_ids" ]; then
	pass "the runner work directory belongs to the runner account"
else
	fail "the runner work directory belongs to ${work_ids:-no account}, not
        ${runner_ids:-the missing runner account}; the runner cannot initialize a job"
fi

# THE WHOLE HOME IS THE RUNNER'S. A tool that creates ~/.config/<tool> or
# ~/.cache/<tool> on first use fails with EACCES under a directory the build left
# to root, which is how an installer run with the builder's HOME broke jobs
# (measured 2026-09-21: /home/runner/.config/NuGet, from the build's own dotnet).
if [ -n "$runner_ids" ]; then
	check_runner_home "$MNT" "${runner_ids%%:*}" "${runner_ids#*:}"
fi

AGENT="$MNT/usr/local/bin/billet-agent"

# SYSTEMD DOES NOT CREATE A LOGIN ENVIRONMENT. The agent runs as root and drops
# privileges with setpriv, so the account switch alone supplies neither a writable
# home nor the ordinary account identity variables. Tool installers can complete
# and then fail when the tool first asks for its per-user cache.
runner_environment=1
for assignment in '"HOME=/home/runner"' '"USER=runner"' '"LOGNAME=runner"' \
	'"ACTIONS_RUNNER_RETURN_JOB_RESULT_FOR_HOSTED=true"'; do
	if ! grep -Eq "^[[:space:]]*${assignment}$" "$AGENT" 2>/dev/null; then
		runner_environment=0
	fi
done
if ! grep -Fq 'env -i "$EXEC_ENV" "${cmd[@]}" 3<<BILLET_RUNNER_ENV' "$AGENT" 2>/dev/null ||
	! grep -Fq '"${runner_env[@]}")' "$AGENT" 2>/dev/null; then
	runner_environment=0
fi
if ! grep -Fq '"ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE=${ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE:-}"' "$AGENT" 2>/dev/null; then
	runner_environment=0
fi
if [ "$runner_environment" -eq 1 ]; then
	pass "the guest agent establishes the runner account environment"
else
	fail "the guest agent does not launch jobs with HOME=/home/runner, USER=runner and
        LOGNAME=runner, or does not request the authoritative one-job result; setup
        actions can lose their user cache and Docker writes cannot be gated safely"
fi

# THE LAUNCH READS THE JOB'S ENVIRONMENT FROM DESCRIPTOR 3 (#352), so an image
# without the helper that reads it starts no runner at all: every job would fail
# at its first instant, on a guest that booted and registered nothing. And the
# helper is this tree's, byte for byte, because a job's running proves only that
# the helper worked, not that it kept every value out of an argument list.
# The agent is compared whole for the same reason: every substring this gate
# looks for survives an agent that hands the stream to an external printf, whose
# argv would then carry it. It is the quoted AGENT here-document of the build
# script that sits beside this one, so the installed file is exactly its body.
EXEC_ENV_SOURCE="${EXEC_ENV_SOURCE:-$(cd "$(dirname "$0")/.." && pwd)/internal/guestassets/exec-env.sh}"
AGENT_SOURCE="${AGENT_SOURCE:-$(cd "$(dirname "$0")" && pwd)/build-guest-image.sh}"
agent_expected=$(mktemp)
if awk 'on && $0 == "AGENT" { done = 1; exit } on { print } index($0, "<<\047AGENT\047") { on = 1 }
	END { exit done ? 0 : 1 }' "$AGENT_SOURCE" >"$agent_expected" && [ -s "$agent_expected" ] &&
	cmp -s "$agent_expected" "$AGENT" &&
	[ -f "$MNT/usr/local/bin/billet-exec-env" ] && [ -x "$MNT/usr/local/bin/billet-exec-env" ] &&
	cmp -s "$EXEC_ENV_SOURCE" "$MNT/usr/local/bin/billet-exec-env" &&
	grep -Fq 'EXEC_ENV="${EXEC_ENV:-/usr/local/bin/billet-exec-env}"' "$AGENT" 2>/dev/null; then
	pass "the guest agent launches the runner through billet-exec-env, with no value in argv"
else
	fail "the image's agent is not the AGENT here-document of build-guest-image.sh, or it
        has no executable /usr/local/bin/billet-exec-env identical to
        internal/guestassets/exec-env.sh; the runner's environment is handed to that
        helper on descriptor 3, and only the exact files prove no value is in an argv"
fi
rm -f "$agent_expected"

# THE JOB-COMPLETED HOOK the agent names wherever it started the guest monitor.
# The runner runs it inside the job, so it is this tree's, byte for byte: only the
# exact file proves it prints nothing into the job's log and always exits 0.
JOB_COMPLETED_HOOK_SOURCE="${JOB_COMPLETED_HOOK_SOURCE:-$(cd "$(dirname "$0")/.." && pwd)/internal/guestassets/job-completed-hook.sh}"
JOB_COMPLETED_HOOK="$MNT/usr/local/lib/billet/job-completed-hook.sh"
if [ -f "$JOB_COMPLETED_HOOK" ] && [ -x "$JOB_COMPLETED_HOOK" ] &&
	cmp -s "$JOB_COMPLETED_HOOK_SOURCE" "$JOB_COMPLETED_HOOK"; then
	pass "the job-completed hook asks the guest monitor for its final batch"
else
	fail "no executable /usr/local/lib/billet/job-completed-hook.sh identical to
        internal/guestassets/job-completed-hook.sh; a monitored job's final batch
        would reach the node only on SIGTERM, after GitHub recorded the job"
fi

# THE JOB-STARTED HOOK the agent names wherever it started the terminal server, and the unit it
# starts. The hook runs inside the job and writes to its log, so it is this tree's, byte for byte.
JOB_STARTED_HOOK_SOURCE="${JOB_STARTED_HOOK_SOURCE:-$(cd "$(dirname "$0")/.." && pwd)/internal/guestassets/job-started-hook.sh}"
JOB_STARTED_HOOK="$MNT/usr/local/lib/billet/job-started-hook.sh"
if [ -f "$JOB_STARTED_HOOK" ] && [ -x "$JOB_STARTED_HOOK" ] &&
	cmp -s "$JOB_STARTED_HOOK_SOURCE" "$JOB_STARTED_HOOK"; then
	pass "the job-started hook says how to attach to a job"
else
	fail "no executable /usr/local/lib/billet/job-started-hook.sh identical to
        internal/guestassets/job-started-hook.sh; a job's log would not say how to reach its VM"
fi
GUEST_ATTACH_UNIT="$MNT/etc/systemd/system/billet-guest-attach.service"
if [ -f "$GUEST_ATTACH_UNIT" ] &&
	grep -Fxq 'ExecStart=/usr/libexec/billet/billet guest attach-serve' "$GUEST_ATTACH_UNIT"; then
	pass "the terminal server is a unit of its own, which outlives the runner"
else
	fail "no billet-guest-attach.service running billet guest attach-serve; a job on a tier with
        debug.attach could not be attached to, and a held VM would serve nothing"
fi

GUEST_ATTACH_WORKSPACE_UNIT="$MNT/etc/systemd/system/billet-guest-attach-workspace.service"
if [ -f "$GUEST_ATTACH_WORKSPACE_UNIT" ] &&
	grep -Fxq 'ExecStart=/usr/libexec/billet/billet guest attach-serve --dir /run/billet/checkout --secrets /run/billet/secrets' \
		"$GUEST_ATTACH_WORKSPACE_UNIT"; then
	pass "a workspace's terminal server is a unit of its own, starting in its checkout with its secrets"
else
	fail "no billet-guest-attach-workspace.service running billet guest attach-serve in the checkout
        with the workspace's secrets; a workspace could not be attached to"
fi

# THE CLONE'S STATUS SERVICE (#1150): a unit of its own, root's, which only a workspace's
# agent starts, so it is wanted by no target; a guest without it proves a barrier revision
# that says it clones, and its host would wait for an answer that never comes.
GUEST_CLONE_UNIT="$MNT/etc/systemd/system/billet-guest-clone.service"
if [ -f "$GUEST_CLONE_UNIT" ] && [ ! -L "$GUEST_CLONE_UNIT" ] &&
	grep -Fxq 'ExecStart=/usr/libexec/billet/billet guest clone serve' "$GUEST_CLONE_UNIT" &&
	! grep -q '^\[Install\]' "$GUEST_CLONE_UNIT" && ! grep -q '^User=' "$GUEST_CLONE_UNIT" &&
	[ -z "$(find "$MNT/etc/systemd" "$MNT/usr/lib/systemd" -name 'billet-guest-clone.service' -path '*.wants/*' 2>/dev/null)" ]; then
	pass "a workspace's clone has a status service of its own, root's, which only its agent starts"
else
	fail "no billet-guest-clone.service of its own running billet guest clone serve, enabled nowhere;
        a workspace's host could never be told what became of its clone"
fi

# BILLET_GUEST_AGENT_UNIT_READER_BEGIN
# THE CODING AGENT'S UNITS ARE READ AS SYSTEMD READS THEM (#1463): a unit says exactly the
# settings the build writes, each in its section, once, and nothing else, so a setting moved
# into another section, cleared by a later empty one, or joined by one that changes what runs
# or as whom (an ExecStartPre, a User) fails; comments are skipped, a key is read with space
# about its =, and a line continued onto the next fails, since this reading does not join it;
# so does a CR or a NUL, either of which ends a line for systemd and not for this reading, and
# a section but [Unit] and [Service], whole. Each wanted setting is "[Section]/Key=Value",
# "=*" taking any value; the verdict is the function's status, and a unit that cannot be read
# fails.
guest_agent_unit_says() {
	local unit=$1 verdict size bare
	shift
	if ! size=$(wc -c <"$unit") || ! bare=$(tr -d '\r\000' <"$unit" | wc -c) || [ "$size" != "$bare" ]; then
		return 1
	fi
	if ! verdict=$(GUEST_UNIT_WANTED=$(printf '%s\n' "$@") awk '
		BEGIN { n = split(ENVIRON["GUEST_UNIT_WANTED"], list, "\n"); for (i = 1; i <= n; i++) if (list[i] != "") want[list[i]] = 1 }
		/^[[:space:]]*([#;]|$)/ { next }
		/\\[[:space:]]*$/ { bad = "a continued line"; next }
		/^[[:space:]]*\[/ {
			section = $0
			sub(/^[[:space:]]+/, "", section)
			sub(/[[:space:]]+$/, "", section)
			if (section != "[Unit]" && section != "[Service]") bad = "a section " section
			next
		}
		!/=/ { bad = "a line that sets nothing"; next }
		{
			key = $0
			sub(/^[[:space:]]+/, "", key)
			sub(/[[:space:]]*=.*$/, "", key)
			value = $0
			sub(/^[^=]*=[[:space:]]*/, "", value)
			sub(/[[:space:]]+$/, "", value)
			setting = section "/" key "=" value
			if ((section "/" key "=*") in want) setting = section "/" key "=*"
			if (!(setting in want)) { bad = section "/" key; next }
			if (++seen[setting] > 1) bad = section "/" key " twice"
		}
		END {
			if (bad != "") { print bad; exit }
			for (s in want) if (!(s in seen)) { print "no " s; exit }
			print "ok"
		}' "$unit"); then
		return 1
	fi
	[ "$verdict" = ok ]
}

# guest_unit_dropins prints everything in the image at $MNT that could change the unit named
# $1 beside its own file, in every directory systemd loads a unit from (the administrator's,
# its control and attached ones, the runtime's and its generators', the local and the
# vendor's): a drop-in directory of its own, of each of its name's prefixes at a dash
# (billet-.service.d and on), or of every service (service.d), any link to it, an alias whose own
# drop-ins would apply to it, and a unit of its name anywhere but /etc/systemd/system, which the
# gate reads, and which one of a higher priority would shadow. One that is there is printed, and so is a directory
# that could not be searched; nothing printed is none there.
guest_unit_dropins() {
	local name=$1 prefix="" dir d i links
	local -a names=(service.d "$1.d") parts
	IFS=- read -ra parts <<<"${name%.service}"
	for ((i = 0; i < ${#parts[@]} - 1; i++)); do
		prefix+="${parts[i]}-"
		names+=("$prefix.service.d")
	done
	for dir in etc/systemd/system.control run/systemd/system.control run/systemd/transient \
		run/systemd/generator.early etc/systemd/system etc/systemd/system.attached run/systemd/system \
		run/systemd/system.attached run/systemd/generator usr/local/lib/systemd/system usr/lib/systemd/system \
		lib/systemd/system run/systemd/generator.late; do
		# THE IMAGE'S OWN LIB, never a link it holds to where the host would resolve it: usr/lib,
		# where such a link leads in the image, is searched itself.
		if [ "${dir%%/*}" = lib ] && [ -L "$MNT/lib" ]; then
			continue
		fi
		# A DIRECTORY THAT CANNOT BE SEARCHED is no proof that nothing is in it.
		if [ -e "$MNT/$dir" ] && { [ ! -d "$MNT/$dir" ] || [ ! -r "$MNT/$dir" ] || [ ! -x "$MNT/$dir" ]; }; then
			echo "/$dir (not searched)"
			continue
		fi
		for d in "${names[@]}"; do
			if [ -e "$MNT/$dir/$d" ] || [ -L "$MNT/$dir/$d" ]; then
				echo "/$dir/$d"
			fi
		done
		# A UNIT OF THE SAME NAME ANYWHERE BUT THE ONE READ, which one of a higher priority would
		# shadow.
		if [ "$dir" != etc/systemd/system ] && { [ -e "$MNT/$dir/$name" ] || [ -L "$MNT/$dir/$name" ]; }; then
			echo "/$dir/$name"
		fi
		if [ -d "$MNT/$dir" ]; then
			if ! links=$(find "$MNT/$dir" -type l -lname "*$name" -print); then
				echo "/$dir (not searched)"
			elif [ -n "$links" ]; then
				echo "$links"
			fi
		fi
	done
}
# BILLET_GUEST_AGENT_UNIT_READER_END

# BILLET_GUEST_AGENT_STATE_GATE_BEGIN
# THE CODING AGENT'S STATE SERVICE (#1324): a unit of its own, root's, which only a
# workspace's agent starts, so no target wants or requires it; a guest without it answers
# its host nothing of what its agent is doing, which the host shows as unknown. A search
# for what enables it that fails is no proof that nothing does. It says exactly what the
# build writes, read as systemd reads it, and no drop-in changes it (#1463): no account of
# its own, and always started again.
GUEST_AGENT_STATE_UNIT="$MNT/etc/systemd/system/billet-guest-agent-state.service"
guest_agent_state_searched=0
if guest_agent_state_enabled=$(find "$MNT/etc/systemd" "$MNT/usr/lib/systemd" \( -path '*.wants/*' -o \
	-path '*.requires/*' \) -name 'billet-guest-agent-state.service'); then
	guest_agent_state_searched=1
fi
if [ -f "$GUEST_AGENT_STATE_UNIT" ] && [ ! -L "$GUEST_AGENT_STATE_UNIT" ] &&
	guest_agent_unit_says "$GUEST_AGENT_STATE_UNIT" '[Unit]/Description=*' '[Unit]/StartLimitIntervalSec=0' \
		'[Service]/Type=exec' '[Service]/ExecStart=/usr/libexec/billet/billet guest agent serve' \
		'[Service]/Restart=always' '[Service]/RestartSec=1' '[Service]/StandardOutput=journal' \
		'[Service]/StandardError=journal' &&
	[ -z "$(guest_unit_dropins billet-guest-agent-state.service)" ] &&
	[ "$guest_agent_state_searched" = 1 ] && [ -z "$guest_agent_state_enabled" ]; then
	pass "a workspace's coding agent has a state service of its own, root's, which only its agent starts"
else
	fail "no billet-guest-agent-state.service of its own running billet guest agent serve, enabled nowhere;
        a workspace's host could never be told what its coding agent is doing"
fi
# BILLET_GUEST_AGENT_STATE_GATE_END

# BILLET_GUEST_AGENT_SUPERVISE_GATE_BEGIN
# THE CODING AGENT'S SUPERVISOR (#1391): a unit of its own, root's, which only a workspace's
# agent starts, so no target wants or requires it; a guest without it leaves an agent that
# crashes ended, as before it. A search for what enables it that fails is no proof that
# nothing does. Root's alone, so no account of its own: one could neither keep the
# supervisor's record nor restart the agent's unit; and always started again. The coding
# agent's unit's reload is the restart it asks, of the attempt it names. Each unit says exactly
# what the build writes, read as systemd reads it, and no drop-in changes either (#1463): a
# reload moved out of [Service], or cleared, is none.
GUEST_AGENT_SUPERVISE_UNIT="$MNT/etc/systemd/system/billet-guest-agent-supervise.service"
GUEST_CODING_AGENT_UNIT="$MNT/etc/systemd/system/billet-guest-coding-agent.service"
guest_agent_supervise_searched=0
if guest_agent_supervise_enabled=$(find "$MNT/etc/systemd" "$MNT/usr/lib/systemd" \( -path '*.wants/*' -o \
	-path '*.requires/*' \) -name 'billet-guest-agent-supervise.service'); then
	guest_agent_supervise_searched=1
fi
if [ -f "$GUEST_AGENT_SUPERVISE_UNIT" ] && [ ! -L "$GUEST_AGENT_SUPERVISE_UNIT" ] &&
	[ -f "$GUEST_CODING_AGENT_UNIT" ] && [ ! -L "$GUEST_CODING_AGENT_UNIT" ] &&
	guest_agent_unit_says "$GUEST_AGENT_SUPERVISE_UNIT" '[Unit]/Description=*' '[Unit]/StartLimitIntervalSec=0' \
		'[Service]/Type=exec' '[Service]/ExecStart=/usr/libexec/billet/billet guest agent supervise' \
		'[Service]/Restart=always' '[Service]/RestartSec=1' '[Service]/StandardOutput=journal' \
		'[Service]/StandardError=journal' &&
	guest_agent_unit_says "$GUEST_CODING_AGENT_UNIT" '[Unit]/Description=*' '[Service]/Type=oneshot' \
		'[Service]/RemainAfterExit=yes' '[Service]/TimeoutStopSec=5' \
		'[Service]/ExecStart=/usr/libexec/billet/billet guest agent start --request /run/billet/agent-start.json' \
		'[Service]/ExecReload=/usr/libexec/billet/billet guest agent start --request /run/billet/agent-start.json --restart /run/billet/agent-restart' \
		'[Service]/StandardOutput=journal' '[Service]/StandardError=journal' &&
	[ -z "$(guest_unit_dropins billet-guest-agent-supervise.service)" ] &&
	[ -z "$(guest_unit_dropins billet-guest-coding-agent.service)" ] &&
	[ "$guest_agent_supervise_searched" = 1 ] && [ -z "$guest_agent_supervise_enabled" ]; then
	pass "a workspace's coding agent has a supervisor of its own, root's, which only its agent starts"
else
	fail "no billet-guest-agent-supervise.service of its own running billet guest agent supervise, enabled
        nowhere, beside a coding agent's unit whose reload is its restart; a workspace's coding agent that
        crashes would never be started again"
fi
# BILLET_GUEST_AGENT_SUPERVISE_GATE_END

# THE SECRETS' RECEIVER (#1008, ADR-043): a unit of its own, root's, which only a fork's
# hold starts and waits for, so it is wanted by no target; a guest without it proves a
# barrier revision that says it receives secrets, and every fork of its golden is refused.
GUEST_SECRETS_UNIT="$MNT/etc/systemd/system/billet-guest-secrets.service"
if [ -f "$GUEST_SECRETS_UNIT" ] && [ ! -L "$GUEST_SECRETS_UNIT" ] &&
	grep -Fxq 'ExecStart=/usr/libexec/billet/billet guest secrets serve' "$GUEST_SECRETS_UNIT" &&
	grep -Fxq 'Type=notify' "$GUEST_SECRETS_UNIT" && ! grep -q '^\[Install\]' "$GUEST_SECRETS_UNIT" &&
	! grep -q '^User=' "$GUEST_SECRETS_UNIT" &&
	[ -z "$(find "$MNT/etc/systemd" "$MNT/usr/lib/systemd" -name 'billet-guest-secrets.service' -path '*.wants/*' 2>/dev/null)" ]; then
	pass "a workspace's secrets have a receiver of their own, root's, which only a fork's hold starts"
else
	fail "no billet-guest-secrets.service of its own running billet guest secrets serve, waited for
        and enabled nowhere; a fork of a golden built from this image would never be released"
fi

# BILLET_GUEST_CHECKOUT_GATE_BEGIN
# THE CHECKOUT SERVICE (#1039): a unit of its own, root's, always started again, which
# only a workspace's agent starts once its checkout is mounted, so no target wants or
# requires it; a guest without it answers no host what its checkout holds, and every
# removal without discard of a workspace from a golden of this image is refused. A search
# for what enables it that fails is no proof that nothing does.
GUEST_CHECKOUT_UNIT="$MNT/etc/systemd/system/billet-guest-checkout.service"
guest_checkout_searched=0
if guest_checkout_enabled=$(find "$MNT/etc/systemd" "$MNT/usr/lib/systemd" \( -path '*.wants/*' -o \
	-path '*.requires/*' \) -name 'billet-guest-checkout.service'); then
	guest_checkout_searched=1
fi
if [ -f "$GUEST_CHECKOUT_UNIT" ] && [ ! -L "$GUEST_CHECKOUT_UNIT" ] &&
	grep -Fxq 'ExecStart=/usr/libexec/billet/billet guest checkout serve --checkout /run/billet/checkout' \
		"$GUEST_CHECKOUT_UNIT" &&
	grep -Fxq 'Restart=always' "$GUEST_CHECKOUT_UNIT" && grep -Fxq 'StartLimitIntervalSec=0' "$GUEST_CHECKOUT_UNIT" &&
	! grep -q '^\[Install\]' "$GUEST_CHECKOUT_UNIT" && ! grep -q '^User=' "$GUEST_CHECKOUT_UNIT" &&
	[ "$guest_checkout_searched" = 1 ] && [ -z "$guest_checkout_enabled" ]; then
	pass "a workspace's checkout has a service of its own, root's, which only its agent starts"
else
	fail "no billet-guest-checkout.service of its own running billet guest checkout serve, always started
        again and enabled nowhere; every removal without discard of a workspace of this image is refused"
fi
# BILLET_GUEST_CHECKOUT_GATE_END

DOCKER_CACHE="$MNT/usr/local/bin/billet-docker-cache"
if [ -x "$DOCKER_CACHE" ] && grep -Fq '[ "$status" = 100 ]' "$DOCKER_CACHE" &&
	grep -Fq '/v1/docker-store' "$DOCKER_CACHE" &&
	grep -Fq '/v1/docker-store/ready' "$DOCKER_CACHE"; then
	pass "the Docker image store is mounted and prepares only a clean runner result"
else
	fail "the Docker cache helper is absent or can prepare a failed runner result for
	        host-side publication"
fi

DOCKER_DAEMON="$MNT/etc/docker/daemon.json"
if [ -r "$DOCKER_DAEMON" ] && jq -e '
	.features["containerd-snapshotter"] == false and
	.["storage-driver"] == "overlay2" and
	.bip == "172.17.0.1/16"
' "$DOCKER_DAEMON" >/dev/null; then
	pass "Docker keeps pulled images inside the cache-backed data root on a pinned gateway"
else
	fail "Docker is not pinned to overlay2 under /var/lib/docker; fresh Docker 29
        installations keep image content in /var/lib/containerd and bypass the cache"
fi

# READ FROM WHAT THE BUILD RECORDED, not from the runner tarball. The tarball
# ships no version file of its own -- this gate reported exactly that on its first
# real run -- so the build writes /etc/billet-image at the moment it unpacks the
# runner, which is the only point where what-was-downloaded and what-was-installed
# are the same fact.
if [ -r "$MNT/etc/billet-image" ]; then
	installed=$(sed -n 's/^RUNNER_VERSION=\(.*\)$/\1/p' "$MNT/etc/billet-image" |
		tr -d '[:space:]')

	if [ -z "$installed" ]; then
		fail "/etc/billet-image records no runner version"
	else
		pass "runner version $installed"
	fi

	if [ -n "$MANIFEST" ] && [ -r "$MANIFEST" ]; then
		claimed=$(jq -r '.runner_version' "$MANIFEST")

		if [ "$installed" != "$claimed" ]; then
			fail "the manifest claims runner $claimed and the image carries $installed; the
        thirty-day expiry is judged from the manifest, so the fleet would stop being
        sent jobs on a date derived from the wrong number"
		else
			pass "the manifest agrees with the image"
		fi
	fi
else
	fail "no /etc/billet-image, so nothing records which runner this image carries and
        the manifest's claim cannot be checked against the disk"
fi

# --- docker ----------------------------------------------------------------

if [ -x "$MNT/usr/bin/dockerd" ] || [ -x "$MNT/usr/sbin/dockerd" ]; then
	pass "dockerd is installed"
else
	fail "no dockerd; every container step would fail"
fi

if [ -x "$MNT/usr/bin/docker" ]; then
	pass "the docker client is installed"
else
	fail "no docker client"
fi

# THE SHIM IS WHAT MAKES `type=gha` FROM A CONTAINER-DRIVER BUILDER WORK WITH
# NO WORKFLOW CHANGE: it points the buildx client's cache URL at the adapter,
# because the runner sets that URL per step and nothing else billet controls can.
#
# THE TWO COPIES DIFFER IN THEIR FIRST LINE ONLY: the host's runs under bash, which
# keeps the runner's hyphenated `docker exec -e INPUT_...` variables dash drops
# (#746), and the one a job container mounts stays on /bin/sh. So the host's copy is
# compared with the shared one given bash, under pipefail.
DOCKER_SHIM="$MNT/usr/local/bin/docker"
if [ -x "$DOCKER_SHIM" ] && grep -Fq 'ACTIONS_RESULTS_URL=$BILLET_ACTIONS_CACHE_URL' "$DOCKER_SHIM" &&
	grep -Fq 'exec "$real" "$@"' "$DOCKER_SHIM" &&
	[ -x "$MNT/opt/billet/bin/docker" ] &&
	[ "$(head -n 1 "$DOCKER_SHIM")" = "#!/bin/bash" ] &&
	[ "$(head -n 1 "$MNT/opt/billet/bin/docker")" = "#!/bin/sh" ] &&
	sed '1s|^#!/bin/sh$|#!/bin/bash|' "$MNT/opt/billet/bin/docker" | cmp -s - "$DOCKER_SHIM"; then
	pass "the docker shim points a build's BuildKit cache client at billet's adapter"
else
	fail "no docker shim at /usr/local/bin/docker (under bash) and /opt/billet/bin/docker (under sh),
        the same script past their first line; on an interception tier a type=gha export from a
        container-driver builder fails with an x509 error unless the workflow names the adapter
        itself, and a hyphenated action input never reaches a job container"
fi

# THE IMAGE REDISTRIBUTES BILLET AND THE CONTAINER HOOK, and their licenses require
# the notices with the copy: billet's third-party notices beside its binary, and
# beside upstream.js the hook's MIT license and the licenses of what it bundles.
if [ -s "$MNT/opt/billet/THIRD_PARTY_NOTICES" ] &&
	[ -s "$MNT/usr/local/lib/billet/container-hook/LICENSE" ] &&
	[ -s "$MNT/usr/local/lib/billet/container-hook/THIRD_PARTY_NOTICES" ]; then
	pass "billet's third-party notices and the container hook's are in the image"
else
	fail "the image carries billet or the container hook without its notices
        (/opt/billet/THIRD_PARTY_NOTICES, /usr/local/lib/billet/container-hook/LICENSE,
        /usr/local/lib/billet/container-hook/THIRD_PARTY_NOTICES)"
fi

check_image_notices "$MNT"
check_image_sources "$MNT"

# THE CONTAINER HOOK PUTS THAT SHIM INSIDE A JOB CONTAINER. The reference hook is
# vendored beside billet's wrapper, the runner is pointed at the wrapper, and the
# job hook prepends the shim's directory to every step's PATH.
CONTAINER_HOOK="$MNT/usr/local/lib/billet/container-hook/index.js"
if [ -r "$CONTAINER_HOOK" ] && grep -Fq 'systemMountVolumes' "$CONTAINER_HOOK" &&
	[ -s "$MNT/usr/local/lib/billet/container-hook/upstream.js" ] &&
	grep -Fq 'ACTIONS_RUNNER_CONTAINER_HOOKS=/usr/local/lib/billet/container-hook/index.js' "$AGENT" &&
	grep -Fq '/opt/billet/bin >>"$GITHUB_PATH"' "$AGENT"; then
	pass "the container hook mounts the docker shim into job containers"
else
	fail "the container hook, its vendored reference, the runner's pointer to it or the
        GITHUB_PATH entry is missing; a docker client inside a container: job cannot
        reach billet's cache adapter for a type=gha export"
fi

# THE BUILD CACHES NEED BILLET INSIDE THE GUEST: the go command runs it as
# GOCACHEPROG and Bazel as its credential helper. The agent configures neither
# without the binary, so a missing one is a tier that silently builds cold.
GUEST_BILLET="$MNT/usr/libexec/billet/billet"
if [ -x "$GUEST_BILLET" ] && [ -s "$GUEST_BILLET" ] && [ ! -L "$GUEST_BILLET" ] &&
	grep -Fq 'exec /usr/libexec/billet/billet cache credential-helper "$@"' \
		"$MNT/usr/libexec/billet/bazel-credential-helper" &&
	[ -x "$MNT/usr/libexec/billet/bazel-credential-helper" ] &&
	[ "$(readlink "$MNT/opt/billet/bin/billet")" = /usr/libexec/billet/billet ] &&
	[ "$(readlink "$MNT/opt/billet/bin/bazel-credential-helper")" = /usr/libexec/billet/bazel-credential-helper ] &&
	grep -Fq 'runner_env+=("GOCACHEPROG=$JOB_BILLET cache gocacheprog")' "$AGENT" &&
	grep -Fq 'build --credential_helper=' "$AGENT" &&
	grep -Fq 'helper = $JOB_BILLET cache git-credential' "$AGENT"; then
	pass "billet is in the guest for the go, bazel and git caches"
else
	fail "no billet at /usr/libexec/billet/billet, no bazel credential helper beside it, no
        link to each from /opt/billet/bin, or an agent that does not configure them; a
        tier with the go, bazel or git cache would build cold"
fi

# A GOLDEN BUILD HOLDS BEFORE IT READS ANYTHING PER-LEASE (ADR-017, #508), through
# billet in the guest. An agent that cannot hold is a golden build its node can never
# capture, and a fork that is never released.
if [ -x "$GUEST_BILLET" ] && grep -Fq 'hold=$(fetch hold-for-capture)' "$AGENT" &&
	grep -Fq '"${GUEST_BILLET:-/usr/libexec/billet/billet}" guest hold' "$AGENT"; then
	pass "the agent holds a golden build for its capture through billet guest hold"
else
	fail "the agent does not hold a golden build for its capture, or billet is not in the
        guest to hold it; no golden could be captured from this image"
fi

# A WORKSPACE MOUNTS ITS CHECKOUT ONLY AFTER THE HOST HAS SWAPPED IT IN (ADR-017, #976).
# An agent without the branch reads a workspace's metadata as a job's, finds no
# registration and stops, leaving a workspace that runs with no checkout.
if grep -Fq 'workload=$(fetch workload)' "$AGENT" && grep -Fq 'bytes=$(fetch checkout-bytes)' "$AGENT" &&
	grep -Fq 'dir=$(fetch checkout-dir)' "$AGENT" &&
	grep -Fq 'mkfs.ext4 -q -E nodiscard -L billet-checkout "$checkout_dev"' "$AGENT"; then
	pass "the agent mounts a workspace's checkout once the host has attached it"
else
	fail "the agent does not mount a workspace's checkout; a workspace launched from this image would
        have none"
fi

# NOTHING REACHES A WORKSPACE BUT THROUGH ITS DELIVERY STAGE (#976), first in its branch:
# an agent without it would mount the checkout and leave what was delivered unread in the
# metadata, with nothing to refuse a kind it does not receive.
if grep -Fq 'if ! receive_deliveries; then' "$AGENT" && grep -Fq 'deliveries=$(fetch deliveries)' "$AGENT"; then
	pass "the agent receives what is delivered to a workspace at its one stage"
else
	fail "the agent has no delivery stage; what is delivered to a workspace launched from this image would be
        left unread"
fi

# A WORKSPACE'S GIT ASKS BILLET FOR ITS REPOSITORY TOKEN (#1001): an agent that does not
# tell it to would leave the token its host delivers unused, and every push would fail.
if grep -Fq 'configure_git' "$AGENT" && grep -Fq 'guest repository-token' "$AGENT" &&
	grep -Fq 'credential.https://github.com.useHttpPath true' "$AGENT"; then
	pass "the agent tells a workspace's git to ask billet for its repository token"
else
	fail "the agent does not tell a workspace's git to ask billet for its repository token; a workspace
        launched from this image could not push"
fi

buildx_plugin=""
for candidate in \
	usr/local/lib/docker/cli-plugins/docker-buildx \
	usr/local/libexec/docker/cli-plugins/docker-buildx \
	usr/lib/docker/cli-plugins/docker-buildx \
	usr/libexec/docker/cli-plugins/docker-buildx; do
	if [ -x "$MNT/$candidate" ]; then
		buildx_plugin="/$candidate"
		break
	fi
done
if [ -n "$buildx_plugin" ]; then
	pass "the Docker Buildx CLI plugin is installed at $buildx_plugin"
else
	fail "no Docker Buildx CLI plugin; workflows using docker buildx would fail"
fi

compose_plugin=""
for candidate in \
	usr/local/lib/docker/cli-plugins/docker-compose \
	usr/local/libexec/docker/cli-plugins/docker-compose \
	usr/lib/docker/cli-plugins/docker-compose \
	usr/libexec/docker/cli-plugins/docker-compose; do
	if [ -x "$MNT/$candidate" ]; then
		compose_plugin="/$candidate"
		break
	fi
done
if [ -n "$compose_plugin" ]; then
	pass "the Docker Compose CLI plugin is installed at $compose_plugin"
else
	fail "no Docker Compose CLI plugin; workflows using docker compose would fail"
fi

# --- what workflows assume is there ----------------------------------------

# CHECKED HERE BECAUSE THE FAILURE IS OTHERWISE INVISIBLE.
#
# zstd is the one that matters most and the one a human would never notice
# missing: actions/cache picks its compression by shelling out to it, falls back
# to gzip when it is absent, and folds the choice into the CACHE VERSION HASH. An
# image without it produces caches that can never match one from a github-hosted
# runner -- same key, permanent miss, no error anywhere. Nothing about a running
# job says so, which is exactly why it belongs in a gate.
#
# unzip and tar throw from inside @actions/tool-cache rather than reporting
# anything about the image, so a missing one surfaces as "this action is broken".
for tool in zstd unzip zip tar wget rsync gcc make; do
	found=""

	for dir in usr/bin usr/sbin bin sbin usr/local/bin; do
		if [ -x "$MNT/$dir/$tool" ]; then
			found="/$dir/$tool"

			break
		fi
	done

	if [ -n "$found" ]; then
		pass "$tool is installed"
	else
		fail "no $tool. Workflows assume it: without zstd every actions/cache entry this
        fleet writes has a different version hash from a github-hosted one and can never
        be restored, and without unzip or tar the setup-* actions throw from inside
        @actions/tool-cache"
	fi
done

check_filesystem_ready "$IMAGE"
check_image_machine "$MNT"
check_github_cli "$MNT"
check_browser_engine "$MNT"
check_components_left_out "$MNT"
check_completer "$MNT"
check_manifest_components
check_hosted_tools "$MNT"

# --- parity with github's declaration ---------------------------------------

# EVERY PACKAGE GITHUB SAYS IS THERE, CHECKED AGAINST dpkg RATHER THAN A PATH.
#
# THE EXPECTED SET IS ITERATED, NOT THE INSTALLED ONE. That direction is the whole
# value: walking what happens to be installed and reporting it can never notice an
# absence, which is the shape of gate this project has already been bitten by
# twice. Here the pinned declaration is the list, and anything on it that dpkg
# does not report is named individually.
#
# dpkg-query, NOT A FILE TEST. Most of these packages install no binary of their
# own name -- libssl-dev, tzdata, locales, fonts-noto-color-emoji -- so a path
# check would report failures for packages that are correctly present, and the
# noise would make the real absences unreadable.

if [ ! -r "$TOOLSET_FILE" ]; then
	fail "cannot read the pinned toolset at $TOOLSET_FILE, so nothing can check that this
        image carries what github's declaration says it does"
elif ! chroot "$MNT" /usr/bin/dpkg-query --version >/dev/null 2>&1; then
	fail "the image has no working dpkg-query, so package parity cannot be established"
else
	# ONE dpkg-query CALL, not one per package: seventy-four chroots is slow
	# enough to matter in a gate that runs on every build.
	installed=$(chroot "$MNT" /usr/bin/dpkg-query -W -f '${Package} ${Status}\n' 2>/dev/null |
		awk '$4 == "installed" {print $1}' | sort)

	if result=$(declared_packages_missing_from "$TOOLSET_FILE" "$installed"); then
		pass "all $result packages from github's declaration are installed"
	else
		status=$?

		if [ "$status" -eq 2 ]; then
			fail "the pinned toolset declares no packages; this gate would pass an image
        carrying nothing, which is exactly the vacuous check it exists to avoid"
		else
			fail "github's declaration names these packages and this image does not have them:
       $result

        Every one is something a workflow may reasonably assume, so the failure it
        causes arrives inside somebody's job rather than here."
		fi
	fi
fi

# A `pip` -- not just `pip3` -- must resolve on the default PATH, the way the
# github-hosted image ships one. setup-python's `cache: pip` runs `pip cache dir`
# through io.which('pip', true), which throws the instant no `pip` answers; the
# hosted image's system pip is the backstop this guest was missing, so the lookup
# no longer depends on the toolcache entry's PATH addition holding.
#
# Each check runs AS THE RUNNER ACCOUNT (setpriv), under a scrubbed environment
# (env -i) carrying only the runner's effective PATH -- not sbin -- and its HOME.
# That is the context setup-python actually runs in: a root chroot inheriting the
# builder's env would let PYTHONHOME or PIP_CONFIG_FILE mask a real fault. Running
# `--version` proves the shebang chain rather than a stat a symlinked build host
# would satisfy. It is deliberately NOT `pip cache dir`: this image is mounted
# read-only (a mount that replayed a journal would modify what it checks), and pip
# disables -- and errors -- its cache when it cannot create the directory, so
# `pip cache dir` would test the mount's writability, not the image. The cache
# directory is written at job time from a writable home; the image property is that
# pip resolves and runs, which `--version` establishes.
runner_pip=(setpriv --reuid=runner --regid=runner --clear-groups
	/usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin HOME=/home/runner)
for tool in pip pip3 python; do
	if chroot "$MNT" "${runner_pip[@]}" "$tool" --version >/dev/null 2>&1; then
		pass "$tool resolves and runs on the runner's default PATH"
	else
		fail "no working $tool on the runner's default PATH. setup-python's cache: pip
        runs io.which('pip', true), which throws when no pip -- not pip3 -- resolves,
        exactly as it did before python3-pip and python-is-python3 were installed"
	fi
done

# The hosted image writes break-system-packages so a `pip install` against the
# system python survives PEP 668; without it the system pip resolves but refuses to
# install, which fails later and more confusingly than an absent pip. The builder
# owns the exact file, so compare it BYTE FOR BYTE: a second section's override (an
# [install] break-system-packages = false) or the token under an unrelated section
# would leave `pip install` refusing while a line-match passed. cmp, not command
# substitution, so an embedded NUL or a stray trailing newline cannot slip past.
if cmp -s "$MNT/etc/pip.conf" <(printf '%s\n' '[global]' 'break-system-packages = true'); then
	pass "the system pip may install past PEP 668, as it does on a hosted runner"
else
	fail "/etc/pip.conf is not the expected two-line break-system-packages file; a
        workflow that pip installs against the system python may fail here where a
        hosted runner succeeds"
fi

# --- the toolcache ---------------------------------------------------------

# check_toolcache_entries walks what is under each tool: a full semver, the machine's
# directory, and the marker beside it. A function so it can be run without a loop mount.
check_toolcache_entries() {
	local toolcache_entries tool versiondir version

	toolcache_entries=0

	# EVERY ONE BILLET BAKES. PyPy and Ruby were installed by the shared installer
	# and checked by nothing, so the gate reported success about half a toolcache.
	for tool in "${TOOLCACHE_TOOLS[@]}"; do
		for versiondir in "$TOOLCACHE/$tool"/*; do
			[ -d "$versiondir" ] || continue

			version=$(basename "$versiondir")

			# A FULL SEMVER OR IT IS INVISIBLE. tool-cache keeps only directories that
			# parse as an explicit version when resolving a range, so `20` is skipped
			# rather than matched by `node-version: 20`.
			#
			# A REGEX ANCHORED AT BOTH ENDS, NOT A SHELL GLOB. `[0-9]*.[0-9]*.[0-9]*`
			# is three "digit followed by anything" runs: it accepts `1.2.3junk`,
			# `1.2.3.4` and `1x.2y.3z`, which are exactly the names a botched
			# extraction produces and which tool-cache then refuses to parse. The
			# glob passes them and the gate reports a toolcache that is invisible to
			# every range request.
			if ! printf '%s' "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
				fail "$tool/$version is not a full semver, so a workflow asking for a
        range will never match it"

				continue
			fi

			if [ ! -d "$versiondir/$TOOLCACHE_ARCH" ]; then
				fail "$tool/$version has no $TOOLCACHE_ARCH directory"
				continue
			fi

			# THE MARKER IS A SIBLING, and its absence makes the entry invisible however
			# complete it is.
			if [ ! -f "$versiondir/$TOOLCACHE_ARCH.complete" ]; then
				fail "$tool/$version has no $TOOLCACHE_ARCH.complete marker beside its arch directory,
        so tool-cache treats it as a half-finished download and ignores it"
				continue
			fi

			pass "toolcache $tool $version"
			toolcache_entries=$((toolcache_entries + 1))
		done
	done

	if [ "$toolcache_entries" -eq 0 ]; then
		fail "the toolcache directory exists and holds nothing usable"
	fi
}

# EVERY ONE OF THESE FAILS SILENTLY, WHICH IS WHY THEY ARE ASSERTED.
#
# A toolcache entry that is subtly wrong does not break a job. `setup-node` simply
# does not find it, downloads a couple of hundred megabytes, and succeeds -- so the
# only symptom is that jobs are as slow as they were before the toolcache existed,
# and nothing anywhere says why. Four separate mistakes produce exactly that:
#
#   - the marker file missing, or written INSIDE the arch directory rather than
#     beside it, which is where tool-cache stats for it
#   - a version directory that is not a full semver, which the range resolver skips
#     entirely rather than matching loosely
#   - `x86_64` instead of `x64`
#   - `python` instead of `Python`, which the actions spell inconsistently
TOOLCACHE="$MNT/opt/hostedtoolcache"

if [ ! -d "$TOOLCACHE" ]; then
	fail "no toolcache at /opt/hostedtoolcache; every job would download a runtime the
        image was supposed to contain, and nothing would report it"
else
	check_toolcache_entries

# check_toolcache_coverage asserts every line the declaration names has an entry.
#
# A FUNCTION SO IT CAN BE RUN WITHOUT A LOOP MOUNT. Everything else in this file
# needs root and a mounted image; this section needs only $TOOLCACHE and
# $TOOLSET_FILE, and it is where the two failures that cost the most were --
# a loop that ran zero times and reported success, and a declared `*` that
# glob-expanded against the working directory. Both are cheap to test and were
# untestable while this was inline.
check_toolcache_coverage() {
	local tool declared_globs glob prefix found versiondir candidate

	# AN EMPTY LIST IS A FAILURE, NOT AN EMPTY LOOP. `"${arr[@]}"` on an UNSET
	# array is not an error under `set -u` -- bash expands it to nothing -- so a
	# renamed or unsourced list makes this function check every tool it was given,
	# which is none, and report success. That is the vacuous check the comment
	# below is about, arriving through the refactor that was meant to remove a
	# duplicated list. Caught by a test, not by reading it.
	if [ "${#TOOLCACHE_TOOLS[@]}" -eq 0 ]; then
		fail "no toolcache tools are named, so this check would iterate nothing and
        report success. TOOLCACHE_TOOLS is what the gate walks; an empty one means
        it was renamed or never sourced."

		return
	fi

	for tool in "${TOOLCACHE_TOOLS[@]}"; do
		# THE DECLARATION IS CAPTURED AND CHECKED BEFORE IT IS ITERATED.
		#
		# `for glob in $(jq ...)` runs zero times when the tool is absent, its
		# version list is empty, or jq errors -- and a loop that runs zero times
		# records nothing, so the gate reports success having checked nothing.
		# The entries already on disk keep the earlier non-zero count happy, so
		# nothing else notices either. That is precisely the vacuous check this
		# section was written to replace, reintroduced one level up.
		declared_globs=$(jq -r --arg t "$tool" \
			'.toolcache[] | select(.name == $t) | .versions[]' "$TOOLSET_FILE" 2>/dev/null ||
			true)

		if [ -z "$(printf '%s' "$declared_globs" | tr -d '[:space:]')" ]; then
			fail "the pinned toolset declares no $tool versions. Either the declaration is
        malformed or upstream renamed the tool -- the names are case-sensitive and
        inconsistent ($tool here, but node and go are lowercase while Python and Ruby
        are not). Refusing rather than checking nothing and reporting success."

			continue
		fi

		# READ, NOT `for glob in $declared_globs`. An unquoted variable in a
		# `for` list undergoes PATHNAME EXPANSION as well as word splitting,
		# and CodeQL's declared version is literally `*` -- which expands to
		# every non-dot entry in whatever directory the gate was started from.
		# Measured from the repo root: a three-entry declaration iterated 21
		# times, and the gate failed once per filename, so no image could ever
		# be published. Every earlier declaration was digit-led and only
		# matched a file by accident.
		#
		# THE INSTALLER ALREADY LEARNED THIS. read_toolset_versions reads the
		# same declaration into an array for the same reason and says so in a
		# comment -- the rule was enforced where the versions are used and not
		# where they are checked.
		while IFS= read -r glob; do
			[ -n "$glob" ] || continue

			# THE GLOB IS A LINE, AND ANY PATCH ON IT SATISFIES THE LINE. A
			# workflow asks for `3.10`, not `3.10.21`, so the check is that the
			# line is represented rather than that a particular patch is.
			# THE THREE SHAPES THE DECLARATION USES, and only one of them is
			# already a pattern. `22.*` trims to `22.` and matches 22.20.0.
			# `*` trims to nothing and matches anything, which is what CodeQL
			# means by it. A BARE MINOR IS NEITHER: PyPy declares `3.9`, and
			# trimming a star that is not there leaves `3.9`, which matches
			# `3.90.1` -- a different line entirely, satisfying a promise about
			# 3.9 with an entry for something else. The EC2 gate appends `.`
			# for exactly this case, and a check the two backends disagree
			# about is worse than either.
			case "$glob" in
				*\*) prefix="${glob%\*}" ;;
				*) prefix="$glob." ;;
			esac

			found=""

			for versiondir in "$TOOLCACHE/$tool"/*; do
				[ -d "$versiondir/$TOOLCACHE_ARCH" ] || continue

				candidate=$(basename "$versiondir")

				# NOT `found=... && break`. Under `set -e` an && list whose left
				# side is false returns 1, and a compound command returning 1
				# outside a condition is what set -e exits on -- the idiom this
				# project's guest agent was rewritten to remove.
				case "$candidate" in
					"$prefix"*)
						found="$candidate"
						break
						;;
				esac
			done

			if [ -n "$found" ]; then
				pass "toolcache covers $tool $glob (as $found)"
			elif grep -qxF "$tool $glob" "$TOOLCACHE/.billet-unpublished" 2>/dev/null; then
				# EXCUSED ONLY BY THE BUILD'S OWN RECORD. github declares Ruby
				# 4.0.* and ruby-builder publishes nothing for it, because Ruby
				# 4.0 is not released -- a declaration ahead of reality rather
				# than a download that went wrong. The build writes that file;
				# this reads it. An -x match, so a line cannot be excused by a
				# longer one that happens to contain it.
				pass "toolcache omits $tool $glob, which the build recorded as unpublished"
			else
				fail "github's image offers $tool $glob and this toolcache has no entry on
        that line, and the build did not record it as unpublished. A workflow
        pinning it finds nothing, downloads a runtime, and succeeds -- so the only
        symptom is that the job is as slow as it would be with no toolcache at all,
        and nothing reports why."
			fi
		done <<<"$declared_globs"
	done
}

	# EVERY LINE GITHUB DECLARES HAS AN ENTRY, checked by iterating the DECLARATION.
	#
	# The loop above walks what is on disk, which can report what is there and can
	# never report what is missing -- and "missing" is the whole failure mode: a
	# workflow pinning `python-version: '3.10'` finds nothing, downloads an
	# interpreter, and succeeds. Nothing anywhere says the toolcache was useless.
	# Counting entries does not catch it either, because the other four lines make
	# the count non-zero.
	if [ ! -r "$TOOLSET_FILE" ]; then
		fail "cannot read the pinned toolset at $TOOLSET_FILE, so nothing can check that the
        toolcache covers the versions github's image offers"
	else
		check_toolcache_coverage
	fi

	# THE RUNTIME ANSWERS TO ITS OWN DIRECTORY NAME.
	#
	# setup-node runs `node --version` after finding a cached entry and FAILS THE JOB
	# if it does not exactly equal the version directory it came from. A typo in that
	# name therefore ships a green image whose every node job dies, so the same check
	# happens here where it is cheap.
	for versiondir in "$TOOLCACHE/node"/*; do
		[ -d "$versiondir/$TOOLCACHE_ARCH" ] || continue

		version=$(basename "$versiondir")
		reported=$(chroot "$MNT" "/opt/hostedtoolcache/node/$version/$TOOLCACHE_ARCH/bin/node" --version 2>/dev/null || true)

		if [ "$reported" = "v$version" ]; then
			pass "node $version reports itself as $reported"
		else
			fail "node in $version reports \"$reported\"; setup-node compares exactly this
        against the directory name and fails the job when they differ"
		fi
	done

	# GO IS RUN TOO, FOR THE REASON NODE IS.
	#
	# Everything above it is structural: a directory, an x64 subdirectory, a marker
	# beside it. An empty `go/1.24.0/x64` with a `.complete` marker satisfies every
	# one of those AND the coverage check, so a tar that unpacked to the wrong
	# place, or a download that produced nothing, ships an image whose go toolcache
	# is a set of empty directories. Executing the binary is the only check that
	# distinguishes "the entry exists" from "the entry works".
	#
	# GOVERSION RATHER THAN `go version`, because the latter prints a sentence with
	# the platform in it and the former prints exactly the release name -- which is
	# what has to match the directory.
	#
	# AND THE COMPARISON ALLOWS AN INITIAL RELEASE. go reports "go1.26" from a
	# directory named "1.26.0", because the directory must be a full semver for
	# tool-cache to see it at all while go's own name for that release is not.
	for versiondir in "$TOOLCACHE/go"/*; do
		[ -d "$versiondir/$TOOLCACHE_ARCH" ] || continue

		version=$(basename "$versiondir")
		reported=$(chroot "$MNT" "/opt/hostedtoolcache/go/$version/$TOOLCACHE_ARCH/bin/go" \
			env GOVERSION 2>/dev/null || true)

		if [ "$reported" = "go$version" ] || [ "$reported" = "go${version%.0}" ]; then
			pass "go $version reports itself as $reported"
		else
			fail "go in $version reports \"$reported\". An entry that is structurally
        complete but does not run is one setup-go finds, uses, and fails the job
        with -- or an empty directory nothing here would otherwise notice."
		fi
	done

	# PYTHON'S ENTRY POINTS ARE MADE BY ITS setup.sh, WHICH THIS IMAGE DOES NOT RUN.
	# The tarball ships python3.12 and nothing called `python`, so an image that
	# skipped recreating them has an interpreter nobody can invoke by the name they
	# type.
	for versiondir in "$TOOLCACHE/Python"/*; do
		[ -d "$versiondir/$TOOLCACHE_ARCH" ] || continue

		version=$(basename "$versiondir")

		if [ ! -e "$versiondir/$TOOLCACHE_ARCH/bin/python" ] || [ ! -e "$versiondir/$TOOLCACHE_ARCH/python" ]; then
			fail "python $version is missing bin/python or the root python symlink, which
        its setup.sh creates and this build has to recreate"
			continue
		fi

		# BOTH PIP SURFACES, OR IT IS A GREEN IMAGE WHOSE EVERY PIP JOB DIES.
		# setup-python's `cache: pip` execs a bare `pip`; workflows run `python -m pip`.
		# ensurepip -- skipped once, which shipped an interpreter with neither -- is what
		# makes both exist, so prove both by running them under the mounted image.
		if [ -x "$versiondir/$TOOLCACHE_ARCH/bin/pip" ] &&
			chroot "$MNT" "/opt/hostedtoolcache/Python/$version/$TOOLCACHE_ARCH/bin/pip" --version >/dev/null 2>&1 &&
			chroot "$MNT" "/opt/hostedtoolcache/Python/$version/$TOOLCACHE_ARCH/bin/python" -m pip --version >/dev/null 2>&1; then
			pass "python $version has a working pip executable and module"
		else
			fail "python $version has no working pip; setup-python's cache: pip and
        python -m pip both fail on it, as when ensurepip was skipped"
		fi
	done

	# AND THE TWO THIS GATE USED TO CHECK ONLY STRUCTURALLY.
	#
	# A directory, an x64 subdirectory and a marker beside it are satisfied by a
	# tarball that unpacked to the wrong place -- which is precisely the failure
	# each of these is prone to: ruby-builder's archive is NOT stripped, and pypy's
	# entry points are symlinks this build creates rather than ones the tarball
	# ships. The EC2 gate already executes them, so leaving this one structural made
	# the two backends disagree about what a usable image is. (The CodeQL bundle,
	# which nests under `codeql/`, is check-guest-component.sh's now.)
	#
	# `--version` PROVES THE WHOLE CHAIN: for pypy it resolves two symlinks, and
	# for a shared-library runtime it proves the loader finds what it needs, which
	# no stat can.
	for tool_spec in "PyPy bin/python --version" "Ruby bin/ruby --version"; do
		# PARAMETER EXPANSION RATHER THAN `set --`. At top level `set --` replaces
		# the SCRIPT's positional parameters, and this script reads its image and
		# manifest from $1 and $2. They are captured into variables long before
		# here so nothing breaks today -- which is exactly what makes it the kind
		# of trap a later edit springs.
		tool="${tool_spec%% *}"
		tool_rest="${tool_spec#* }"
		binary="${tool_rest%% *}"
		flag="${tool_rest#* }"

		for versiondir in "$TOOLCACHE/$tool"/*; do
			[ -d "$versiondir/$TOOLCACHE_ARCH" ] || continue

			version=$(basename "$versiondir")

			if chroot "$MNT" "/opt/hostedtoolcache/$tool/$version/$TOOLCACHE_ARCH/$binary" \
				"$flag" >/dev/null 2>&1; then
				pass "$tool $version runs from the toolcache"
			else
				fail "$tool $version has a $TOOLCACHE_ARCH directory and a completion marker and its
        $binary does not run. An entry that is structurally complete but broken is
        one the action finds, uses, and fails the job with."
			fi
		done
	done

	# THE TOOLCHAINS THAT ARE NOT TOOLCACHE ENTRIES, RUN.
	#
	# cmake, pwsh and the dotnet SDKs go on PATH rather than under
	# <tool>/<version>/<arch>, so the loops above cannot see them -- and a tool that
	# is installed and checked by nothing is the failure this file exists to catch.
	# Each is executed rather than stat'ed: dotnet in particular is a launcher that
	# finds its SDKs through DOTNET_ROOT, so a present binary proves nothing about
	# whether a job can build.
	# clang IS HERE BECAUSE apt CREATES NO BARE `clang`. The versioned packages are
	# co-installable, so none of them owns the unsuffixed name, and a check that
	# only counted packages passed against an image where `clang` was not a command
	# at all.
	for spec in "cmake /usr/local/bin/cmake --version" \
		"pwsh /usr/bin/pwsh --version" \
		"clang /usr/bin/clang --version" \
		"clang++ /usr/bin/clang++ --version" \
		"dotnet /usr/bin/dotnet --list-sdks"; do
		name="${spec%% *}"
		rest="${spec#* }"
		bin="${rest%% *}"
		flag="${rest#* }"

		# ITS OWN ERROR IS KEPT, the first lines of it: "does not run" is a verdict,
		# and the next person needs the reason.
		if said=$(chroot "$MNT" /usr/bin/env HOME=/tmp/home "$bin" "$flag" 2>&1 >/dev/null); then
			pass "$name runs from $bin"
		else
			fail "$name does not run from $bin, so a workflow using it fails on an image
        that advertises having it: $(head -n 5 <<<"$said")"
		fi
	done

	# EVERY DOTNET TOOL THE DECLARATION NAMES, RUN BY ITS OWN DECLARED PROBE. The
	# probe and the tool name need not match, and reading the declaration is the
	# whole point of having one.
	declared_dotnet_tools=$(toolset_query '.dotnet.tools[]?.test // empty' "the dotnet tools")

	# AS A JOB RUNS THEM: GitHub installs dotnet tools under /etc/skel, so they are
	# the runner's, found through $HOME/.dotnet/tools on the PATH the image hands
	# every job. root's login shell in a chroot has neither.
	# THE LAST PATH LINE, because the agent passes every line to env -i and the
	# last assignment is the one a job gets.
	job_path=$(grep '^PATH=' "$MNT/etc/billet-image-env" 2>/dev/null | tail -n 1 || true)

	while IFS= read -r probe; do
		[ -n "$probe" ] || continue

		if [ -z "$job_path" ]; then
			fail "the image has no PATH in /etc/billet-image-env, so the dotnet tool probe
        \"$probe\" cannot be run as a job would run it"
		elif said=$(chroot "$MNT" env -i HOME=/home/runner "$job_path" sh -c "$probe" 2>&1 >/dev/null); then
			pass "the dotnet tool probe \"$probe\" runs"
		else
			fail "the declaration names the dotnet tool probe \"$probe\" and it does not run
        on this image: $(head -n 5 <<<"$said")"
		fi
	done <<<"$declared_dotnet_tools"

	# AND IT MUST BE THE DECLARED MAJOR. A `clang` linked to any installed version
	# runs, so the check above passes while a workflow pinning the toolset's default
	# gets a different compiler than the hosted image would have given it.
	clang_default=$(toolset_query '.clang.default_version // empty' "clang's default version")

	if [ -n "$clang_default" ]; then
		clang_on_path=$(chroot "$MNT" /usr/bin/clang --version 2>/dev/null | head -1)

		case "$clang_on_path" in
		*"clang version $clang_default."*)
			pass "the default clang is $clang_default"
			;;
		*)
			fail "the toolset names clang $clang_default as the default and the image reports
        \"$clang_on_path\""
			;;
		esac
	fi

	# AND EVERY DECLARED SDK IS THERE, not merely one of them. `dotnet --list-sdks`
	# succeeding proves the launcher works; a channel that failed to install leaves
	# it succeeding with fewer SDKs than the declaration names.
	declared_sdks=$(toolset_query '.dotnet.versions[]? // empty' "the dotnet channels")
	listed=$(chroot "$MNT" /usr/bin/dotnet --list-sdks 2>/dev/null || true)

	while IFS= read -r channel; do
		[ -n "$channel" ] || continue

		if grep -q "^$channel\." <<<"$listed"; then
			pass "dotnet has an SDK on the $channel channel"
		elif grep -qxF "dotnet $channel" "$TOOLCACHE/.billet-unpublished" 2>/dev/null; then
			pass "dotnet omits $channel, which the build recorded as unpublished"
		else
			fail "the declaration names dotnet $channel and the image has no SDK on it;
        a workflow pinning that channel downloads one"
		fi
	done <<<"$declared_sdks"

	# THE DEFAULT RUNTIMES ARE ON PATH, which nothing checked until something
	# needed them. A toolcache entry is found by an ACTION; a workflow step that
	# runs a bare `node` or `gem` resolves against the system, and this image's apt
	# set carries neither.
	# RESOLVED THROUGH THE IMAGE'S OWN PATH, as a step resolves it: GitHub's node
	# is under /usr/local/bin and its ruby is apt's, under /usr/bin.
	for cmd in node npm ruby gem; do
		if chroot "$MNT" sh -lc "$cmd --version" >/dev/null 2>&1; then
			pass "$cmd resolves on PATH"
		else
			fail "$cmd is not on PATH; a step calling it without setup-node or setup-ruby
        fails on an image that contains several of them"
		fi
	done

	# AND IT IS THE DECLARED DEFAULT, not merely some version. `node.default` is
	# upstream saying which line the system one is, and an image whose bare `node`
	# is a different major breaks steps that never asked for a version.
	node_default=$(toolset_query '.node.default // empty' "node's default version")
	node_on_path=$(chroot "$MNT" /usr/local/bin/node --version 2>/dev/null || true)

	case "$node_on_path" in
		"v$node_default."*) pass "the default node on PATH is $node_on_path" ;;
		*)
			fail "the toolset names node $node_default as the default and PATH has
        \"$node_on_path\""
			;;
	esac

	# EVERY GLOBAL THE DECLARATION NAMES A COMMAND FOR. pipx and node_modules
	# entries carry the command they provide, which is the strongest check
	# available -- a package that installed and left no working command is exactly
	# what a job discovers instead of the image build. The two sections spell the
	# field differently, which is why this asks for both.
	declared_globals=$(toolset_query \
		'(.pipx[]?.cmd // empty), (.node_modules[]?.command // empty)' \
		"the global commands")

	# pipx ITSELF, WHICH THE DECLARATION NEVER NAMES: GitHub's install-python.sh
	# installs it with pip, so it is a command on PATH and no dpkg package.
	if [ -n "$(toolset_query '.pipx[]?.package // empty' "the pipx packages")" ]; then
		if chroot "$MNT" sh -lc "pipx --version" >/dev/null 2>&1; then
			pass "pipx runs, for the pipx packages the declaration names"
		else
			fail "the declaration names pipx packages and the image has no working pipx"
		fi
	fi

	while IFS= read -r cmd; do
		[ -n "$cmd" ] || continue

		if chroot "$MNT" sh -lc "command -v $cmd" >/dev/null 2>&1; then
			pass "the global $cmd is on PATH"
		else
			fail "the declaration names a global providing $cmd and the image has no such
        command"
		fi
	done <<<"$declared_globals"

fi

# --- the JDKs ---------------------------------------------------------------

# EVERY DECLARED VERSION, EXECUTED, WITH ITS VARIABLE POINTING AT IT.
#
# Three things have to hold together and each fails silently on its own: the JDK
# is installed, `java -version` actually runs (a package that unpacked wrong is
# structurally complete and non-functional), and JAVA_HOME_<v>_X64 names that
# directory. The third is the one worth stating: setup-java reads the variable to
# find a JDK already present, so a variable pointing at a directory that does not
# exist is WORSE than no variable at all -- an unset one makes setup-java install
# a JDK and the job succeeds, while a wrong one is trusted and everything
# downstream fails naming none of this.
if [ ! -r "$TOOLSET_FILE" ]; then
	fail "cannot read the pinned toolset, so nothing can check the JDKs"
else
	java_versions=$(toolset_query '.java.versions[]' "the java versions")

	if [ -z "$(printf '%s' "$java_versions" | tr -d '[:space:]')" ]; then
		fail "the pinned toolset declares no java versions; refusing to check nothing and
        report success"
	else
		for v in $java_versions; do
			home="/usr/lib/jvm/temurin-$v-jdk-$JAVA_ARCH"

			if [ ! -d "$MNT$home" ]; then
				fail "the toolset declares java $v and $home does not exist. Every workflow
        using setup-java with that version downloads a JDK on a machine that was
        supposed to have one."

				continue
			fi

			# -XX:-UsePerfData BECAUSE THIS MOUNT IS READ-ONLY. The JVM creates
			# /tmp/hsperfdata_<user> on startup, and this image is mounted ro on
			# purpose -- a mount that replayed a journal would modify the artifact
			# whose digest the manifest published. The same reasoning is why the
			# python check runs `--version` rather than `pip cache dir`: the test
			# must be about the image, not about the mount's writability.
			if ! chroot "$MNT" "$home/bin/java" -XX:-UsePerfData -version >/dev/null 2>&1; then
				fail "java $v is installed at $home and does not run. A package that unpacked
        wrong is structurally complete and non-functional, and nothing above this
        check can tell the difference."

				continue
			fi

			if ! grep -qxF "JAVA_HOME_${v}_X64=$home" "$MNT/etc/billet-image-env"; then
				fail "java $v is installed and JAVA_HOME_${v}_X64 does not name $home.
        setup-java reads that variable to find a JDK already present, so a wrong or
        missing one either sends it to a path that does not exist or makes it
        download a JDK this image already has."

				continue
			fi

			# AND IT HAS A TOOLCACHE ENTRY POINTING AT IT.
			#
			# Everything above proves the JDK is installed and findable through an
			# environment variable. setup-java ALSO looks in the toolcache, and an
			# entry that is missing, unlinked, or lacks its sibling marker is
			# invisible there while every check above still passes — the JDK gets
			# downloaded on a machine that has it, which is the silent failure this
			# whole section exists to prevent.
			#
			# MATCHED BY TARGET RATHER THAN BY RECOMPUTING THE VERSION. The entry
			# is named from the JDK's own release file, and deriving that here
			# would be a second copy of java_toolcache_version to drift against the
			# build. What must be true is that some entry links to THIS jdk and is
			# complete, which is checkable without knowing its name.
			#
			# x64 AND JAVA_HOME_<v>_X64 ON EVERY MACHINE: GitHub's install-java-tools.sh
			# writes those names on arm64 too, and only the directory is the machine's.
			entry=""
			for candidate in "$TOOLCACHE/Java_Temurin-Hotspot_jdk"/*; do
				[ -L "$candidate/x64" ] || continue

				if [ "$(readlink "$candidate/x64")" = "$home" ]; then
					entry="$candidate"

					break
				fi
			done

			if [ -z "$entry" ]; then
				fail "java $v is installed and no toolcache entry links to $home.
        setup-java would not find it there and would download a JDK this image
        already carries."

				continue
			fi

			if [ ! -f "$entry/x64.complete" ]; then
				fail "the java $v toolcache entry $(basename "$entry") has no x64.complete
        marker beside its arch directory, so tool-cache treats it as a
        half-finished download and ignores it."

				continue
			fi

			if ! printf '%s' "$(basename "$entry")" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; then
				fail "the java $v toolcache entry is named $(basename "$entry"), which is not an
        explicit version; tool-cache skips a directory that does not parse as one,
        so the entry is invisible to every range request."

				continue
			fi

			pass "java $v runs, JAVA_HOME_${v}_X64 names it, toolcache entry $(basename "$entry")"
		done

		java_default=$(toolset_query '.java.default' "java's default version")

		if [ -n "$java_default" ] && [ "$java_default" != "null" ] &&
			! grep -qxF "JAVA_HOME=/usr/lib/jvm/temurin-$java_default-jdk-$JAVA_ARCH" \
				"$MNT/etc/billet-image-env"; then
			fail "JAVA_HOME does not name the declared default JDK ($java_default). A bare
        \`java\` or a build tool reading JAVA_HOME gets a different version from a
        hosted runner, which is the kind of difference that surfaces as a compiler
        error in somebody's job."
		fi
	fi
fi

# --- the environment a hosted runner exports --------------------------------

# BOTH HALVES, BECAUSE EITHER ALONE IS SATISFIED BY A BROKEN IMAGE.
#
# The file can exist while nothing reads it, and the agent can read a file that
# is not there. Only the pair means a job actually sees these variables -- and
# the job's environment is built with `env -i`, so a variable that does not reach
# that array does not exist for the job however plainly it is written on disk.
IMAGE_ENV="$MNT/etc/billet-image-env"

if [ ! -r "$IMAGE_ENV" ]; then
	fail "no /etc/billet-image-env, so a job sees none of the variables a hosted runner
        exports. Actions that select a prebuilt binary by reading ImageOS fall back to
        building from source, or fail outright."
elif [ "$(grep -Ec '^ImageOS=[A-Za-z0-9_.-]+$' "$IMAGE_ENV" || true)" != 1 ]; then
	# EXACTLY ONE, NOT AT LEAST ONE. The agent appends every assignment it reads
	# in order, and `env -i` takes the LAST value for a repeated name -- so a
	# second ImageOS line silently overrides the first, and a check that stops at
	# the first match reports the value the job will not see. Zero and two are
	# different bugs with the same fix: say how many there are.
	fail "/etc/billet-image-env must set ImageOS exactly once and sets it
        $(grep -Ec '^ImageOS=' "$IMAGE_ENV" || true) time(s). It is the variable
        third-party actions branch on to pick a prebuilt binary for the platform, and
        a repeated assignment means the job sees the last one rather than this one."
elif [ "$(grep -Ec '^ImageVersion=[A-Za-z0-9_.-]+$' "$IMAGE_ENV" || true)" != 1 ]; then
	fail "/etc/billet-image-env must set ImageVersion exactly once. It is written beside
        ImageOS and read by the same actions."
elif ! grep -Fq 'IMAGE_ENV_FILE:-/etc/billet-image-env' "$AGENT"; then
	fail "the guest agent never reads /etc/billet-image-env, so the file is written into
        the image and no job ever sees it. The job environment is built with env -i:
        a variable absent from that array does not exist for the job."
elif ! grep -Fq 'runner_env+=("$line")' "$AGENT"; then
	fail "the guest agent reads /etc/billet-image-env but does not add what it finds to
        the array the job is launched with, so the read has no effect."
else
	# BEFORE THE LAUNCH, NOT MERELY PRESENT. The array is passed to `env -i` at the
	# launch; anything appended after that point is appended to a variable nobody
	# reads again. Every check above is satisfied by a block sitting below the
	# launch, which is the shape of "the text is there and does nothing".
	#
	# BOTH LINE NUMBERS ARE REQUIRED TO EXIST BEFORE THEY ARE COMPARED. `[ "" -gt
	# 5 ]` is not false, it is an ERROR -- exit 2 with "integer expected" -- and in
	# an elif chain a non-zero condition falls through to the `else` that reports
	# success. So a missing launch marker would have made this check pass silently,
	# which is the exact vacuous shape it was written to prevent.
	env_line=$(grep -n 'IMAGE_ENV_FILE:-/etc/billet-image-env' "$AGENT" | cut -d: -f1 | head -1)
	launch_line=$(grep -n 'BILLET_AGENT_LAUNCH_BEGIN' "$AGENT" | cut -d: -f1 | head -1)

	if [ -z "$env_line" ] || [ -z "$launch_line" ]; then
		fail "cannot locate both the image-environment read and the job launch in the guest
        agent, so their order cannot be established. Without that, a read placed after
        the launch would append to an array nothing uses again."
	elif [ "$env_line" -gt "$launch_line" ]; then
		fail "the guest agent reads /etc/billet-image-env at line $env_line and launches the
        job at line $launch_line, so the variables are added to an array that has
        already been used and no job ever sees them."
	else
		pass "the image declares $(grep -E '^ImageOS=' "$IMAGE_ENV") and the agent passes it to jobs"
	fi
fi

# --- billet's agent --------------------------------------------------------

AGENT="$MNT/usr/local/bin/billet-agent"

if [ -x "$AGENT" ]; then
	pass "the billet agent is installed"

	# THE CONTRACT THE IMAGE ACTUALLY SPEAKS, read out of the installed agent.
	# A manifest is free to claim any number; this is the one that will run.
	contract=$(sed -n 's/^WANT_CONTRACT=\([0-9][0-9]*\)$/\1/p' "$AGENT" | head -1)

	if [ -z "$contract" ]; then
		fail "the agent declares no contract version, so nothing can tell whether it speaks
        to this billet"
	else
		pass "the agent speaks contract $contract"

		if [ -n "$MANIFEST" ] && [ -r "$MANIFEST" ]; then
			claimed=$(jq -r '.guest_contract' "$MANIFEST")

			if [ "$contract" != "$claimed" ]; then
				fail "the manifest advertises contract $claimed and the agent speaks $contract;
        a node would accept this image on the manifest's word and then get microVMs
        that boot and never report"
			else
				pass "the manifest's contract matches the agent's"
			fi
		fi
	fi
else
	fail "no billet agent; microVMs would boot and never register"
fi

ACTIONS_PROXY="$MNT/usr/local/bin/billet-actions-proxy"
if [ -x "$ACTIONS_PROXY" ] &&
	grep -Fq 'results-receiver.actions.githubusercontent.com' "$ACTIONS_PROXY" &&
	grep -Fq 'def node_tunnel' "$ACTIONS_PROXY" &&
	grep -Fq 'def systemd_listener' "$ACTIONS_PROXY"; then
	pass "the guest carries the transparent Actions results passthrough"
else
	fail "the guest has no Actions results passthrough; only the one results origin is
        DNS-remapped to it, so without it interception silently degrades to GitHub's cache"
fi

# THE PASSTHROUGH RUNS ON THE SYSTEM INTERPRETER, which a job cannot reclaim the
# way it reclaims the toolcache, so that interpreter must compile it and load the
# TLS it does for the BuildKit adapter, which catches its own ImportError.
if chroot "$MNT" /usr/bin/python3 -c \
	'import ssl, sys; compile(open(sys.argv[1]).read(), sys.argv[1], "exec"); ssl.create_default_context()' \
	/usr/local/bin/billet-actions-proxy >/dev/null 2>&1; then
	pass "the system python3 compiles the Actions results passthrough and loads ssl"
else
	fail "/usr/bin/python3 cannot compile the Actions results passthrough or load ssl; the
        agent runs it on that interpreter, so interception would never start"
fi

# THE ADAPTER IS PART OF THE INTERCEPTION CONTRACT, so an image that speaks the
# current contract without it is refused here rather than discovered by a build.
# Both halves are checked: the script can serve the plaintext endpoint on the docker gateway,
# and the agent actually starts it -- a script nothing launches is dead code, and
# a unit whose script does not know the mode fails after the guest has booted.
#
# `--mode cache-adapter` AND THE BIND ADDRESS, because those two appear ONLY in
# the startup command. The unit name alone is satisfied by the shutdown line the
# agent runs after every job, so an agent whose startup block had been deleted
# would pass a check keyed on it.
if [ -x "$ACTIONS_PROXY" ] &&
	grep -Fq 'def handle_adapter' "$ACTIONS_PROXY" &&
	grep -Fq 'X-Billet-Cache-Client' "$ACTIONS_PROXY" &&
	grep -Fq 'X-Billet-Cache-Origin' "$ACTIONS_PROXY" &&
	[ -x "$AGENT" ] &&
	grep -Fq -- '--mode cache-adapter' "$AGENT" &&
	grep -Fq -- '--socket-property=ListenStream="$docker_gateway:$actions_cache_port"' "$AGENT" &&
	grep -Fq 'BILLET_ACTIONS_CACHE_URL' "$AGENT"; then
	pass "the guest can serve BuildKit's type=gha cache over plaintext on the docker gateway"
else
	fail "the guest has no plaintext cache adapter, or the agent does not start it; a
        container-driver BuildKit cannot verify the node's leaf, so type=gha would fail
        with x509 on an image this contract says supports it"
fi

DNS_UPSTREAMS="$MNT/usr/local/bin/billet-dns-upstreams"
if [ -x "$DNS_UPSTREAMS" ] && grep -Fq 'billet-dns-upstreams <gateway-ip> <resolv-file>' "$DNS_UPSTREAMS"; then
	pass "the guest carries the container DNS upstream filter"
else
	fail "the guest has no container DNS upstream filter; an unvalidated resolver value
        could reach daemon.json and stop Docker from starting, turning a lost cache
        remap into a dead job"
fi

# --- service ordering -----------------------------------------------------

# ENABLED IS A SYMLINK ON DISK, which is exactly why this can be checked without
# booting. The agent must start, while Docker service and socket activation must
# stay disabled: the agent mounts the cache at /var/lib/docker before starting
# the daemon. Letting either Docker unit autostart opens the daemon on the root
# filesystem first and makes the later cache mount unsafe.
WANTS="$MNT/etc/systemd/system/multi-user.target.wants"
DOCKER_SOCKET="$MNT/etc/systemd/system/sockets.target.wants/docker.socket"

if [ -L "$WANTS/docker.service" ] || [ -e "$WANTS/docker.service" ] ||
	[ -L "$DOCKER_SOCKET" ] || [ -e "$DOCKER_SOCKET" ]; then
	fail "Docker service or socket activation is enabled; it can start before the billet
        agent mounts the image store"
else
	pass "Docker waits for the billet agent to mount its image store"
fi

if [ -L "$WANTS/billet-agent.service" ] || [ -e "$WANTS/billet-agent.service" ]; then
	pass "billet-agent.service is enabled"
else
	fail "billet-agent.service is installed but NOT enabled; the runner would never start"
fi

# systemd-networkd is wanted by a different target.
if [ -e "$MNT/etc/systemd/system/dbus-org.freedesktop.network1.service" ] ||
	[ -e "$MNT/etc/systemd/system/sockets.target.wants/systemd-networkd.socket" ] ||
	[ -e "$MNT/etc/systemd/system/multi-user.target.wants/systemd-networkd.service" ]; then
	pass "systemd-networkd is enabled"
else
	fail "systemd-networkd is not enabled; the guest would have no network and could not
        reach the metadata service"
fi

# --- the guest's own network unit ------------------------------------------

if [ -r "$MNT/etc/systemd/network/10-eth0.network" ]; then
	pass "the guest network unit is present"
else
	fail "no /etc/systemd/network/10-eth0.network; the guest would not configure eth0"
fi

# --- root is locked --------------------------------------------------------

# NOT COSMETIC. An account with no password is not the same as a locked one, and
# this image exists to run other people's code.
if grep -qE '^root:[!*]' "$MNT/etc/shadow" 2>/dev/null; then
	pass "root cannot log in"
else
	fail "the root account is not locked"
fi

# DHCP MUST be keyed on the MAC, not a DUID. The image bakes one /etc/machine-id
# into every clone, so networkd's default DUID client id is identical on every
# guest and dnsmasq hands them all one address -- the collision that stalled large
# downloads. The backend gives each guest a stable per-tap MAC, so ClientIdentifier=mac
# makes each live guest's lease unique and reuses the address when a tap is reused.
if grep -qxE '[[:space:]]*ClientIdentifier=mac' "$MNT/etc/systemd/network/10-eth0.network" 2>/dev/null; then
	pass "DHCP is keyed on the per-guest MAC, so cloned guests do not share a lease"
else
	fail "10-eth0.network does not set ClientIdentifier=mac; cloned guests share the
        machine-id-derived DUID, collide on one DHCP lease, and stall large transfers"
fi

echo

if [ "$FAILED" -ne 0 ]; then
	echo "this image is NOT fit to publish" >&2

	exit 1
fi

echo "the image looks fit to publish"
echo
echo "NOTE: this checked the filesystem's contents, not that it boots. Run"
echo "\`billet images verify\` against a cluster for that; the two catch"
echo "different things and neither replaces the other."

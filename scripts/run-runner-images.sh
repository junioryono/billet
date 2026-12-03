#!/usr/bin/env bash
# run-runner-images.sh: build a guest by running GitHub's own runner-images
# template, step by step, against a booted Ubuntu target (#250).
#
# WHY GITHUB'S SCRIPTS AND NOT BILLET'S. The image GitHub's jobs run on is built by
# ~80 scripts, most of what it contains is decided there rather than in the
# declaration billet reads, and every gap between the two was found by a job
# failing. Running the scripts themselves makes parity hold by construction; what
# billet does differently is one reviewed file, differences.tsv.
#
# WHAT IT RUNS. The plan for its target: scripts/runner-images/plan.json, which a
# test derives from the vendored x64 template
# (upstream/images/ubuntu/templates/build.ubuntu-24_04.pkr.hcl), or plan-arm64.json
# from the arm64 one, at the pinned commit, in the template's order, with the
# template's environment (ADR-022).
#
# WHERE IT RUNS IT. A target driver, BILLET_RI_TARGET, an executable taking:
#   exec ARGV...        run ARGV as root in the target; its status is the step's
#   copy-in SRC DEST    copy a host path into the target with `cp -R` semantics
#                       (DEST an existing directory gets SRC inside it)
#   copy-out SRC DIR    copy a target path into a host directory
#   reboot              reboot the target and return once it runs commands again;
#                       BILLET_RI_NEXT_STEP names the step the build continues from,
#                       for a driver whose reboot ends this process (the AMI's)
# so the same plan runs in a VM, a booted container or a test's fixture.
#
# Environment:
#   BILLET_RI_TARGET         the driver (required)
#   BILLET_RI_SCOPE          what is built: guest-x64, guest-arm64, ami-x64 or
#                            ami-arm64 (required); it chooses the plan, the toolset
#                            and the differences that apply
#   BILLET_RI_FROM           the step to start at, 1 for the first (default 1): a
#                            build resumed after its driver's reboot ended it
#   BILLET_RI_IMAGE_VERSION  the image version GitHub's scripts record (required)
#   BILLET_RI_OUT            where downloads land (required)
#   BILLET_RI_DIR            the vendored tree (default: beside this script)
#   BILLET_RI_TOOLSET        the toolset declaration (default: billet's vendored copy
#                            for the scope's architecture)
#   BILLET_RI_TOOLSET_PIN    the file naming its digest (default: billet's
#                            internal/runnerimages/pinned.txt, the x64 digest on its
#                            first line and the arm64 one on its `arm64` line)
#   BILLET_RI_PLAN           the plan (default: the scope's, in $BILLET_RI_DIR)
#   BILLET_RI_DIFFERENCES    the difference list (default: $BILLET_RI_DIR/differences.tsv)
#   BILLET_RI_GITHUB_TOKEN_FILE
#                            a file holding a token GitHub's API accepts, which
#                            prepare:github-api-credentials gives the template's curl
#                            for api.github.com alone (optional: without one the
#                            template asks anonymously, 60 times an hour per address);
#                            its directory must be private and on a tmpfs, because the
#                            curl configuration is staged beside it
#   BILLET_RI_GITHUB_DIR     the directory in the target the credential is made a
#                            fresh directory of its own in (default /run/billet-ri;
#                            tests only)
#   BILLET_RI_RETRY_WAIT     seconds a retried step waits before its next attempt
#                            (default 30, or 0 under BILLET_RI_NO_PAUSE=1; tests only)
#   BILLET_GITHUB_API        the API's base URL (default https://api.github.com;
#                            tests only)
#   BILLET_RI_NO_PAUSE=1     skip the template's pause_before sleeps and a retry's
#                            wait (tests only)
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
fail() {
	echo "run-runner-images: $*" >&2
	exit 1
}

# THE SCOPE IS REQUIRED, not defaulted: a guest build that ran the AMI's differences,
# or an arm64 machine that ran the x64 plan, builds an image no gate was written for.
scope=${BILLET_RI_SCOPE:-}
case "$scope" in
guest-x64 | ami-x64)
	scope_plan=plan.json
	scope_toolset=toolset-2404.json
	;;
guest-arm64 | ami-arm64)
	scope_plan=plan-arm64.json
	scope_toolset=toolset-2404-arm64.json
	;;
'') fail "BILLET_RI_SCOPE names nothing to build; say guest-x64, guest-arm64, ami-x64 or ami-arm64" ;;
*) fail "BILLET_RI_SCOPE is $scope, which is not guest-x64, guest-arm64, ami-x64 or ami-arm64" ;;
esac

dir=${BILLET_RI_DIR:-$here/runner-images}
plan=${BILLET_RI_PLAN:-$dir/$scope_plan}
differences=${BILLET_RI_DIFFERENCES:-$dir/differences.tsv}
toolset=${BILLET_RI_TOOLSET:-$here/../internal/runnerimages/$scope_toolset}
toolset_pin=${BILLET_RI_TOOLSET_PIN:-$here/../internal/runnerimages/pinned.txt}

from=${BILLET_RI_FROM:-1}
case "$from" in
'' | *[!0-9]* | 0*) fail "BILLET_RI_FROM is '$from', which is not a step number counted from 1" ;;
esac

[ -n "${BILLET_RI_TARGET:-}" ] || fail "BILLET_RI_TARGET names no target driver"
[ -x "$BILLET_RI_TARGET" ] || fail "the target driver $BILLET_RI_TARGET is not executable"
[ -n "${BILLET_RI_IMAGE_VERSION:-}" ] || fail "BILLET_RI_IMAGE_VERSION is not set"
[ -n "${BILLET_RI_OUT:-}" ] || fail "BILLET_RI_OUT is not set"
[ -f "$plan" ] || fail "no plan at $plan"
[ -f "$differences" ] || fail "no difference list at $differences"
command -v jq >/dev/null || fail "jq is required to read the plan"

retry_wait=${BILLET_RI_RETRY_WAIT:-30}
[ "${BILLET_RI_NO_PAUSE:-}" != 1 ] || retry_wait=${BILLET_RI_RETRY_WAIT:-0}
case "$retry_wait" in
'' | *[!0-9]*) fail "BILLET_RI_RETRY_WAIT is '$retry_wait', which is not a number of seconds" ;;
esac

github_token_file=${BILLET_RI_GITHUB_TOKEN_FILE:-}
github_parent=${BILLET_RI_GITHUB_DIR:-/run/billet-ri}
# A NAME THE TARGET'S ANSWER CAN CARRY WHOLE: what is made under it is recognised
# by its name, a line of that answer.
case "$github_parent" in
/*) ;;
*) fail "BILLET_RI_GITHUB_DIR is '$github_parent', which is not an absolute path" ;;
esac
case "$github_parent" in
*[!A-Za-z0-9/._-]*) fail "BILLET_RI_GITHUB_DIR holds a character the target's answer could not carry" ;;
esac
# THE CREDENTIAL'S OWN DIRECTORY, made fresh in the target and named here once it
# is: only what this run made is ever removed.
github_dir=""
github_api=${BILLET_GITHUB_API:-https://api.github.com}
github_staged=""
github_stage=""
# A TOKEN NAMED AND NOT THERE IS REFUSED NOW, not asked about an hour in: a build
# given one expects its lookups answered with it.
if [ -n "$github_token_file" ] && [ ! -r "$github_token_file" ]; then
	fail "BILLET_RI_GITHUB_TOKEN_FILE names $github_token_file, which cannot be read"
fi

# EVERY TARGET CALL READS NOTHING: a step that reads stdin would otherwise read the
# plan this script is iterating, and a plan read to its end is a build that
# reports success over steps it never ran.
target() { "$BILLET_RI_TARGET" "$@" </dev/null; }

# THE PREPARES billet runs before a step that assumes something about the host
# GitHub builds on. Each runs in the target as root. Named in differences.tsv,
# so the file stays the whole account of what differs.
prepare_waagent_conf() {
	target exec sh -c 'test -e /etc/waagent.conf || : >/etc/waagent.conf'
}

# THE daemon.json THE GUEST SHIPS, the one file build-guest-image.sh installs too,
# and it must be the first one dockerd reads, because what it pulls lands in
# whichever store it started with.
prepare_docker_daemon() {
	target exec mkdir -p /etc/docker &&
		target copy-in "$here/../internal/guestassets/docker-daemon.json" /etc/docker/daemon.json
}

prepare_build_user() {
	target exec sh -c 'id runner >/dev/null 2>&1 || useradd --create-home --uid 1001 --shell /bin/bash runner
		printf "runner ALL=(ALL) NOPASSWD:ALL\n" >/etc/sudoers.d/runner
		chmod 0440 /etc/sudoers.d/runner'
}

# GITHUB'S TESTS ASSERT A FEW THINGS ABOUT AZURE, OR ABOUT THE MACHINE THEY RUN
# ON, that a billet guest or the container it is built in does not have. Each is
# one named test marked skipped, in the copy every step runs its tests from, by a
# prepare on or before the first step that can select it (a script's
# invoke_tests runs a file mid-build, optionally filtered by Pester FullName);
# every other test in the suite still runs.
#
# skip_upstream_test marks the test called NAME in FILE skipped: whatever follows
# the name on its It line (a conditional -Skip, say) gives way to -Skip. EXACTLY
# ONE LINE MUST MATCH, so a renamed or duplicated test stops the build here
# rather than failing it, or running unskipped, an hour later; the file is
# rewritten only when one did.
skip_upstream_test() {
	local program='
		BEGIN { want = "It \"" ENVIRON["name"] "\"" }
		{
			at = index($0, want)
			if (at > 0 && substr($0, 1, at - 1) ~ /^[ \t]*$/ && $0 ~ /\{[ \t]*$/) {
				print substr($0, 1, at - 1) want " -Skip {"
				marked++
				next
			}
			print
		}
		END {
			if (marked != 1) {
				printf "%s has %d tests named \"%s\", want exactly one\n",
					FILENAME, marked + 0, ENVIRON["name"] > "/dev/stderr"
				exit 1
			}
		}'
	# THREE ARGUMENTS OR NOTHING IS WRITTEN: a transport that drops one would hand
	# awk the wrong program and rewrite the file from its output.
	target exec sh -c '
		[ "$#" -eq 3 ] || { echo "skip_upstream_test: given $# arguments in the target, want 3" >&2; exit 1; }
		if name=$2 awk "$3" "$1" >"$1.billet"; then
			cat "$1.billet" >"$1" && rm -f "$1.billet"
		else
			rm -f "$1.billet"
			exit 1
		fi' sh "$1" "$2" "$program"
}

# A Firecracker guest's disks are virtio (vd*), neither Azure's sd* nor nvme*.
prepare_system_tests_virtio() {
	skip_upstream_test /imagegeneration/tests/System.Tests.ps1 \
		"All SCSI and NVMe devices have read_ahead_kb set to 128"
}

# THE ROOT FILESYSTEM'S MOUNT OPTIONS reach an Azure VM through GRUB, which a
# billet guest does not boot through, and the build's container sees the
# builder's /proc/cmdline and the image's filesystem as the builder mounted it.
# The GRUB drop-in configure-environment.sh writes is still tested.
prepare_system_tests_rootflags() {
	skip_upstream_test /imagegeneration/tests/System.Tests.ps1 \
		"Kernel command line contains the root filesystem mount options" &&
		skip_upstream_test /imagegeneration/tests/System.Tests.ps1 \
			"Root filesystem is mounted with the relaxed durability options"
}

# billet's apt source names two HTTPS mirrors as two repositories rather than
# GitHub's mirror list; install_cloud_base in build-guest-image.sh writes it.
# install-apt-common.sh is the first step that runs the apt tests.
prepare_apt_tests_two_mirrors() {
	skip_upstream_test /imagegeneration/tests/Apt.Tests.ps1 \
		"Apt sources resolve through the mirror list"
}

# configure-environment.sh writes the root filesystem's mount options as a GRUB
# drop-in and then runs update-grub under bash -e; Ubuntu's cloud root filesystem
# carries no GRUB, and a billet guest's kernel is booted directly. This stand-in
# answers that one call and removes itself, so the image ships no update-grub. A
# real one is refused rather than hidden.
prepare_grub_absent() {
	target exec sh -c '
		stand_in=/usr/sbin/update-grub
		if [ -e "$stand_in" ] || [ -L "$stand_in" ]; then
			echo "$stand_in exists, so this image has a GRUB the stand-in would hide" >&2
			exit 1
		fi
		printf "%s\n" "#!/bin/sh" "# billet-update-grub-stand-in" \
			"echo \"update-grub: a billet guest boots its kernel directly; no GRUB to update\" >&2" \
			"rm -f -- \"\$0\"" >"$stand_in" &&
			chmod 0755 "$stand_in"'
}

# THE TEMPLATE ASKS GITHUB'S API FOR RELEASES, anonymously: its helpers'
# get_github_releases_by_version and a handful of scripts' own curl calls, dozens a
# build, against 60 an hour per address. A builder sharing its address with other
# jobs was refused at step 60 (403, run 46353230041, #993). With a token given,
# the template's curl answers api.github.com with it: a netrc naming that host
# alone, found through a .curlrc in CURL_HOME, which the environment wrapper
# is told to export to root's steps, and to no other. No upstream byte changes.
#
# ON A tmpfs IN THE TARGET, PROVED, never on the image's disk: a file written there
# and removed would still be in the published image's free blocks. It is removed
# before the first step run as runner, whom the template gives passwordless sudo,
# and no step from there on asks the API (a placement test holds that); the
# runner's exit removes it whatever happened.
#
# ASKED ONCE BEFORE ANYTHING RUNS: a token GitHub refuses, or one curl did not
# send, fails the build at its first step rather than at the first lookup an hour
# in. What the answer says is numbers; the token is in no argv and no output.
prepare_github_api_credentials() {
	if [ -z "$github_token_file" ]; then
		echo "no GitHub API token was given: the template asks GitHub's API anonymously, 60 times an hour per address"
		return 0
	fi
	local made status first fs parent answer code body verdict limit remaining reset value
	# ONCE, EVER: a second would make a second directory, of which only one is ever
	# removed, or put the token back after a step run as runner.
	if [ -n "$github_dir" ]; then
		echo "the GitHub API credential is already staged; it is prepared once, on the plan's first step" >&2
		return 1
	fi
	# A FRESH DIRECTORY, ITS NAME AND THEN ITS FILESYSTEM, from one command: the
	# directory is this run's from the moment its name is printed, even when what
	# follows fails, so the exit removes it whatever is said of it next, and
	# nothing that was there before is ever in scope.
	status=0
	made=$(target exec sh -c 'mkdir -p -- "$1" && d=$(mktemp -d "$1/github.XXXXXX") && printf "%s\n" "$d" &&
		stat -f -c %T -- "$d"' sh "$github_parent") || status=$?
	first=${made%%$'\n'*}
	case "$first" in
	# EXACTLY WHAT mktemp MAKES OF github.XXXXXX, so a name cut short in the answer
	# is no name, and nothing shorter beside it is ever taken for this run's.
	"$github_parent"/github.[A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9])
		github_dir=$first
		github_staged=1
		;;
	esac
	if [ "$status" -ne 0 ]; then
		echo "could not make the credential's directory under $github_parent in the target and tell what filesystem it is on, so the token is not written there" >&2
		return 1
	fi
	if [ -z "$github_staged" ] || [ "$made" = "$first" ]; then
		echo "the target answered for the credential's directory with something other than a new one under $github_parent and its filesystem" >&2
		return 1
	fi
	fs=${made#*$'\n'}
	if [ "$fs" != tmpfs ]; then
		echo "$github_dir is on ${fs:-an unnamed filesystem} in the target, not a tmpfs, and the token would be written into the image" >&2
		return 1
	fi
	# STAGED BESIDE THE TOKEN, on the tmpfs its giver keeps it on: this machine's
	# /tmp may be a disk, which would keep what was removed from it.
	if ! parent=$(dirname -- "$github_token_file") || [ -z "$parent" ] ||
		! github_stage=$(mktemp -d "$parent/runner.XXXXXX"); then
		echo "could not make a directory beside the token file to stage its configuration in" >&2
		return 1
	fi
	"$here/github-api-credentials.sh" "$github_token_file" "$github_stage" "$github_dir" || return 1
	target copy-in "$github_stage/netrc" "$github_dir/netrc" &&
		target copy-in "$github_stage/.curlrc" "$github_dir/.curlrc" &&
		target exec chmod 0600 -- "$github_dir/netrc" "$github_dir/.curlrc" || return 1
	# FORGOTTEN ONLY ONCE GONE: a failed removal stays the exit's to retry.
	rm -rf -- "$github_stage" || return 1
	github_stage=""

	if ! answer=$(target exec "$with_environment" "--curl-home=$github_dir" \
		curl -sS --connect-timeout 20 --max-time 60 -w '\n%{http_code}' -- "$github_api/rate_limit"); then
		echo "could not ask $github_api/rate_limit whether GitHub accepts the token" >&2
		return 1
	fi
	code=${answer##*$'\n'}
	body=${answer%$'\n'*}
	case "$code" in
	200) ;;
	401) echo "GitHub's API refused the token given (HTTP 401)" >&2 && return 1 ;;
	*) echo "$github_api/rate_limit answered HTTP $code, so whether GitHub accepts the token is not known" >&2 && return 1 ;;
	esac
	# JUDGED IN jq, where any number compares: the shell's test errs on one too large,
	# and an error in a condition reads as false. AN ANONYMOUS CALLER'S LIMIT IS 60,
	# so an answer of that is a token curl did not send.
	# ONE DOCUMENT, slurped: a stream of two would be judged by its first.
	verdict=$(jq -rs 'if length != 1 then "unknown" else .[0].resources.core as $c
		| if ($c.limit | type) != "number" or ($c.limit | floor) != $c.limit then "unknown"
		elif $c.limit <= 60 then "anonymous \($c.limit)"
		else "sent \($c.limit) \($c.remaining) \($c.reset)" end end' <<<"$body" 2>/dev/null) || verdict=unknown
	read -r verdict limit remaining reset <<<"$verdict"
	# WHAT IS PRINTED IS DIGITS, or a question mark: the answer is GitHub's text.
	for value in limit remaining reset; do
		case "${!value:-}" in
		'' | *[!0-9]*) printf -v "$value" '?' ;;
		esac
	done
	case "$verdict" in
	sent) ;;
	anonymous)
		echo "$github_api answered with an anonymous caller's limit ($limit an hour): the token was not sent" >&2
		return 1
		;;
	*)
		echo "$github_api/rate_limit answered without a limit, so whether the token was sent is not known" >&2
		return 1
		;;
	esac
	echo "GitHub's API answers the template with the token given: $limit an hour, $remaining left, resetting at $reset"
}

# environment_digest prints cksum's answer for the target's /etc/environment, and
# fails on an answer that is not one whole line of it: a checksum, a length and the
# file's name. Two empty answers, or two cut short alike, would compare equal and
# prove nothing.
environment_digest() {
	local digest
	digest=$(target exec cksum /etc/environment) || return 1
	# THE WHOLE ANSWER, one line: grep -x would take any one line of several.
	[[ $digest =~ ^[0-9]+\ [0-9]+\ /etc/environment$ ]] || return 1
	printf '%s\n' "$digest"
}

# forget_github_credentials removes the credential from the target, before the
# first step run as runner and at the end.
forget_github_credentials() {
	[ -n "$github_staged" ] || return 0
	target exec rm -rf -- "$github_dir" || return 1
	github_staged=""
}

# replace_upstream_line replaces the line of FILE that is exactly OLD with NEW.
# EXACTLY ONE LINE MUST BE OLD, for the reason skip_upstream_test gives; the file
# is rewritten only when one was.
replace_upstream_line() {
	local program='
		$0 == ENVIRON["old"] { print ENVIRON["new"]; replaced++; next }
		{ print }
		END {
			if (replaced != 1) {
				printf "%s has %d lines reading \"%s\", want exactly one\n",
					FILENAME, replaced + 0, ENVIRON["old"] > "/dev/stderr"
				exit 1
			}
		}'
	# A REFUSAL SHOWS WHAT IT WAS GIVEN AND WHAT THE FILE HOLDS NEAR IT: the line as
	# it arrived in the target, byte by byte, and the file's lines that share its
	# first words, so a refusal in the build's last hour says why.
	# FOUR ARGUMENTS OR NOTHING IS WRITTEN, for the same reason: the build's first
	# report edit lost two of them to systemd-run's expansion and awk, handed an
	# empty program, emptied the report (2026-10-20).
	target exec sh -c '
		[ "$#" -eq 4 ] || { echo "replace_upstream_line: given $# arguments in the target, want 4" >&2; exit 1; }
		if old=$2 new=$3 awk "$4" "$1" >"$1.billet"; then
			cat "$1.billet" >"$1" && rm -f "$1.billet"
		else
			rm -f "$1.billet"
			printf "%s" "$2" | od -c | head -n 8 >&2
			words=$(printf "%s" "$2" | sed "s/^[[:space:]]*//" | cut -c1-20)
			status=0
			grep -n -F -- "$words" "$1" >&2 || status=$?
			[ "$status" -ne 1 ] || echo "no line of $1 holds \"$words\"" >&2
			exit 1
		fi' sh "$1" "$2" "$3" "$program"
}

# THE COMPONENTS BILLET MAY NOT SHIP (#584): Google Chrome, Microsoft Edge,
# Firefox, the Android SDK and the CodeQL bundle, whose licenses forbid billet
# redistributing them. Their installers are skipped, and each deployment that
# accepts one runs that installer, and GitHub's tests for it, from the image's
# own /opt/billet/complete before importing the image. What the build still runs
# of GitHub's suite and report must then not expect them: the tests are skipped
# here as GitHub's arm64 image skips the browsers and Android, and the report says
# who installs them. The completer carries the suite unedited.
per_deployment='installed by each billet deployment that accepts its license'

# THE TOOLSET TEST WALKS EVERY TOOLCACHE ENTRY AT DISCOVERY, and the CodeQL bundle
# is one, so a -Skip on its Context would still read a directory that is not
# there; the walk leaves it out instead. Configure-Toolset.ps1 is the first step
# that runs the toolset tests.
prepare_codeql_per_deployment() {
	replace_upstream_line /imagegeneration/tests/Toolset.Tests.ps1 \
		'    $tools = (Get-ToolsetContent).toolcache' \
		'    $tools = (Get-ToolsetContent).toolcache | Where-Object { $_.name -ne "CodeQL" }'
}

# THE FINAL SUITE AND THE SOFTWARE REPORT run in one step, and they are the only
# steps left that read the browsers or Android once their installers are skipped.
# Android's discovery reads the SDK before its Describe can be skipped, so its
# early return, GitHub's arm64 path, is taken unconditionally.
prepare_components_per_deployment() {
	local describe
	for describe in 'Firefox" {' 'Chrome" -Skip:(Test-IsArm64) {' 'Edge" -Skip:(Test-IsArm64) {' \
		'Chromium" -Skip:(Test-IsArm64) {'; do
		replace_upstream_line /imagegeneration/tests/Browsers.Tests.ps1 "Describe \"$describe" \
			"Describe \"${describe%%\"*}\" -Skip {" || return 1
	done
	replace_upstream_line /imagegeneration/tests/Android.Tests.ps1 \
		'Describe "Android" -Skip:(Test-IsArm64) {' 'Describe "Android" -Skip {' &&
		replace_upstream_line /imagegeneration/tests/Android.Tests.ps1 \
			'        if (Test-IsArm64) { return }' '        return' || return 1

	# EACH LINE A VERSION FUNCTION WOULD FILL is given the sentence instead: the
	# report runs under ErrorActionPreference Stop, and every one of them reads a
	# binary that is not there. Each row is the line's start and its call.
	local report=/imagegeneration/SoftwareReport/Generate-SoftwareReport.ps1 start call
	while IFS='|' read -r start call; do
		replace_upstream_line "$report" "$start\$($call))" "$start\"$per_deployment\")" || return 1
	done <<'ENTRIES'
    $tools.AddToolVersion("CodeQL Action Bundle", |Get-CodeQLBundleVersion
    $browsersTools.AddToolVersion("Google Chrome", |Get-ChromeVersion
    $browsersTools.AddToolVersion("ChromeDriver", |Get-ChromeDriverVersion
    $browsersTools.AddToolVersion("Chromium", |Get-ChromiumVersion
    $browsersTools.AddToolVersion("Microsoft Edge", |Get-EdgeVersion
    $browsersTools.AddToolVersion("Microsoft Edge WebDriver", |Get-EdgeDriverVersion
$browsersTools.AddToolVersion("Mozilla Firefox", |Get-FirefoxVersion
$browsersTools.AddToolVersion("Geckodriver", |Get-GeckodriverVersion
ENTRIES
	replace_upstream_line "$report" '    $androidTools.AddTable($(Build-AndroidTable))' \
		"    \$androidTools.AddToolVersion(\"Android SDK\", \"$per_deployment\")" &&
		replace_upstream_line "$report" \
			'    $androidTools.AddHeader("Environment variables").AddTable($(Build-AndroidEnvironmentTable))' \
			"    # billet: the Android environment is written by each deployment's completion (#584)"
}

prepares=" waagent-conf docker-daemon build-user system-tests-virtio system-tests-rootflags apt-tests-two-mirrors grub-absent codeql-per-deployment components-per-deployment github-api-credentials "

staging=$(mktemp -d)
# THE CREDENTIAL GOES WHATEVER HAPPENED: a refused prepare, a failed step or a
# signal leaves neither its staged copy nor the target's.
on_exit() {
	# EVERY REMOVAL IS ATTEMPTED: errexit holds in a trap, so one that failed would
	# otherwise end it before the next.
	[ -z "$github_stage" ] || rm -rf -- "$github_stage" ||
		echo "run-runner-images: could not remove the GitHub API credential staged at $github_stage" >&2
	[ -z "$github_staged" ] || target exec rm -rf -- "$github_dir" ||
		echo "run-runner-images: could not remove the GitHub API credential from $github_dir in the target" >&2
	rm -rf "$staging" || echo "run-runner-images: could not remove $staging" >&2
}
trap on_exit EXIT

# source_path is a plan path on the host: the vendored tree, or the one shared
# copy for a file billet already vendors and verifies elsewhere.
source_path() {
	case "$1" in
	images/ubuntu/toolsets/"$scope_toolset") printf '%s\n' "$toolset" ;;
	images/ubuntu/toolsets/*) fail "the plan names $1, which is not $scope's declaration" ;;
	*) printf '%s\n' "$dir/upstream/$1" ;;
	esac
}

# THE DIFFERENCE LIST IS READ WHOLE BEFORE ANYTHING RUNS, so an entry naming a step
# the plan no longer has, or a prepare this script does not implement, stops the
# build rather than being skipped over an hour in. It is kept as two lookup files
# rather than associative arrays, which the bash a Mac runs tests under lacks.
skips=$staging/skips
prepare_steps=$staging/prepares
retries=$staging/retries
replaced=$staging/replaced
: >"$skips"
: >"$prepare_steps"
: >"$retries"
: >"$replaced"
ids=$(jq -r '.[].id' "$plan")

# EXACTLY FOUR FIELDS, EACH SAID ONCE. A read that collapses tabs would take a
# missing field from the next one; a step named twice, or skipped and prepared,
# would have one of its entries silently ignored. Every entry's targets are checked
# whichever target this build is, so a misspelt one fails every build, not only the
# build it would have applied to.
problems=$(awk -F'\t' '
	/\r/ { printf "line %d carries a carriage return\n", NR; next }
	/^#/ || /^$/ { next }
	NF != 4 || $1 == "" || $2 == "" || $3 == "" || $4 == "" {
		printf "line %d: want four tab-separated fields, an action, a step, its targets and a reason\n", NR
		next
	}
	$3 != "*" {
		n = split($3, targets, ",")
		for (i = 1; i <= n; i++) {
			if (targets[i] !~ /^(guest-x64|guest-arm64|ami-x64|ami-arm64)$/) {
				printf "line %d: %s is not a target (guest-x64, guest-arm64, ami-x64, ami-arm64, or *)\n", NR, targets[i]
			}
		}
	}
	# A REPLACEMENT BY ITS KIND, so two of one step (each naming its own file and digest)
	# are one action listed twice; two prepares of one step are two actions.
	{ kind = $1; if (kind ~ /^replace:/) kind = "replace" }
	seen[kind FS $2]++ { printf "line %d: %s for %s is listed twice\n", NR, kind, $2 }
	{
		n = split($3 == "*" ? "guest-x64,guest-arm64,ami-x64,ami-arm64" : $3, targets, ",")
		for (i = 1; i <= n; i++) {
			if ($1 == "skip") skipped[targets[i] FS $2] = 1
			entries[targets[i] FS $2]++
		}
	}
	END {
		for (key in skipped) {
			if (entries[key] > 1) {
				split(key, part, FS)
				printf "%s is skipped and given another difference for %s, so one of them would be ignored\n", part[2], part[1]
			}
		}
	}
' "$differences")
[ -z "$problems" ] || fail "differences.tsv: $problems"

while IFS=$'\t' read -r action id targets reason || [ -n "$action" ]; do
	case "$action" in
	'' | '#'*) continue ;;
	esac
	[ -n "$id" ] && [ -n "$targets" ] && [ -n "$reason" ] ||
		fail "a difference without a step, its targets or a reason: $action"
	case ",$targets," in
	*",$scope,"* | ",*,") ;;
	*) continue ;;
	esac
	if ! grep -qxF -- "$id" <<<"$ids"; then
		fail "differences.tsv names $id for $scope, which $(basename "$plan") does not have"
	fi
	case "$action" in
	skip) printf '%s\t%s\n' "$id" "$reason" >>"$skips" ;;
	prepare:*)
		name=${action#prepare:}
		case "$prepares" in
		*" $name "*) ;;
		*) fail "differences.tsv asks for prepare $name, which this runner does not implement" ;;
		esac
		printf '%s\t%s\n' "$id" "$name" >>"$prepare_steps"
		;;
	replace:*)
		# A SCRIPT OF BILLET'S RUNS IN PLACE OF THE STEP'S, derived from the upstream one
		# whose sha256 the entry names: an upstream script that changed since stops the
		# build, so the replacement is looked at again, and dropped once upstream fixes it.
		spec=${action#replace:}
		name=${spec%%:*}
		derived=${spec#*:}
		case "$name" in
		'' | */* | .*) fail "differences.tsv replaces $id with $name, which is not a file name under replacements/" ;;
		esac
		[[ $derived =~ ^[0-9a-f]{64}$ ]] ||
			fail "differences.tsv replaces $id without the sha256 of the upstream script it was derived from"
		[ -f "$dir/replacements/$name" ] ||
			fail "differences.tsv replaces $id with replacements/$name, which is not there"
		upstream=$(jq -r --arg id "$id" \
			'.[] | select(.id == $id and .kind == "shell" and (.script // "") != "" and (.reboots // false) == false) | .script' \
			"$plan")
		[ -n "$upstream" ] || fail "differences.tsv replaces $id, which is not a script step of $(basename "$plan")"
		upstream_path=$(source_path "$upstream") || fail "differences.tsv replaces $id, whose script has no source here"
		upstream_sum=$(sha256sum "$upstream_path" | cut -d ' ' -f 1) || fail "could not hash $upstream_path"
		[ "$upstream_sum" = "$derived" ] ||
			fail "differences.tsv replaces $id with replacements/$name, derived from an upstream script hashing to $derived; the vendored one hashes to $upstream_sum, so look at the replacement again, and drop it if upstream fixed what it changes"
		printf '%s\t%s\n' "$id" "$name" >>"$replaced"
		;;
	retry)
		# ONLY A SCRIPT CAN RUN AGAIN: a file step copies and a reboot is the driver's.
		if ! jq -e --arg id "$id" 'any(.[]; .id == $id and .kind == "shell" and (.reboots // false) == false)' \
			"$plan" >/dev/null; then
			fail "differences.tsv retries $id, which is not a script step of $(basename "$plan")"
		fi
		printf '%s\t%s\n' "$id" "$reason" >>"$retries"
		;;
	*) fail "a difference with an action nobody implements: $action" ;;
	esac
done <"$differences"

# lookup prints column two of every row of FILE whose column one is exactly ID.
lookup() {
	awk -F'\t' -v id="$2" '$1 == id { print $2 }' "$1"
}

# pause turns a Go duration of minutes and seconds (5m0s) into a sleep.
pause() {
	local spec=$1 minutes=0 seconds=0
	[ -z "$spec" ] && return 0
	[ "${BILLET_RI_NO_PAUSE:-}" = 1 ] && return 0
	if [[ $spec =~ ^([0-9]+)m([0-9]+)s$ ]]; then
		minutes=${BASH_REMATCH[1]} seconds=${BASH_REMATCH[2]}
	elif [[ $spec =~ ^([0-9]+)s$ ]]; then
		seconds=${BASH_REMATCH[1]}
	else
		fail "a pause_before the runner cannot read: $spec"
	fi
	sleep $((minutes * 60 + seconds))
}

# THE DECLARATION IS THE PINNED ONE before anything reads it, on this path as on
# the Go side: it decides what every image built from it contains, and a target
# that is not the guest build, whose own check runs before this, would otherwise
# install whatever is on disk.
case "$scope_toolset" in
toolset-2404.json) want_toolset=$(awk 'NR == 1 { print $2 }' "$toolset_pin") ;;
*) want_toolset=$(awk '$1 == "arm64" { print $2 }' "$toolset_pin") ;;
esac
[ -n "$want_toolset" ] || fail "$toolset_pin names no digest for $scope_toolset"
got_toolset=$(sha256sum "$toolset" | cut -d ' ' -f 1) || fail "could not hash $toolset"
[ "$got_toolset" = "$want_toolset" ] ||
	fail "$toolset hashes to $got_toolset and $toolset_pin names $want_toolset for $scope_toolset"

total=$(jq 'length' "$plan")
[ "$from" -le "$total" ] || fail "BILLET_RI_FROM is $from and $(basename "$plan") has $total steps"

mkdir -p "$BILLET_RI_OUT"
target exec mkdir -p /var/tmp/billet-ri

# EVERY STEP STARTS IN THE ENVIRONMENT THE STEPS BEFORE IT BUILT. Packer runs a
# step over ssh and sudo, and PAM's pam_env loads /etc/environment into both: a
# step reads what configure-environment.sh wrote there (AGENT_TOOLSDIRECTORY,
# say). A service started for a step loads nothing, so this wrapper reads the
# file through pam-environment.awk, the one reader of it the build has, and then
# the step's own variables apply on top. A file it cannot read fails the step.
with_environment=/var/tmp/billet-ri/with-environment
cat >"$staging/with-environment" <<'WRAPPER'
#!/bin/sh
# --curl-home=DIR: the step asks GitHub's API with the build's token, from DIR. Said
# by the runner for each step it means, never inferred from what DIR holds.
curl_home=
case "${1:-}" in
--curl-home=*)
	curl_home=${1#--curl-home=}
	shift
	;;
esac
file=${BILLET_RI_ENVIRONMENT:-/etc/environment}
reader=${BILLET_RI_ENVIRONMENT_READER:-/var/tmp/billet-ri/pam-environment.awk}
if [ -e "$file" ]; then
	normalized=$(mktemp) || exit 1
	if ! awk -f "$reader" "$file" >"$normalized"; then
		echo "with-environment: could not read $file" >&2
		rm -f "$normalized"
		exit 1
	fi
	while IFS= read -r line; do
		export "$line"
	done <"$normalized"
	rm -f "$normalized"
fi
if [ -n "$curl_home" ]; then
	export CURL_HOME="$curl_home"
fi
exec "$@"
WRAPPER
chmod 0755 "$staging/with-environment"
target copy-in "$staging/with-environment" "$with_environment" || fail "could not stage the environment wrapper"
target copy-in "$dir/pam-environment.awk" /var/tmp/billet-ri/pam-environment.awk ||
	fail "could not stage the environment reader"

n=0
# THE PLAN IS READ ON ITS OWN DESCRIPTOR, never on stdin, which the steps must not
# be able to reach.
while IFS= read -r step <&3; do
	n=$((n + 1))
	id=$(jq -r .id <<<"$step")
	kind=$(jq -r .kind <<<"$step")
	echo "=== [$n/$total] $id ==="

	# A RESUMED BUILD STARTS WHERE THE REBOOT LEFT IT. What came before ran in the
	# boot that ended at the reboot; nothing of it, a prepare included, runs twice.
	if [ "$n" -lt "$from" ]; then
		echo "ran before the reboot this build resumed from"
		continue
	fi

	reason=$(lookup "$skips" "$id")
	if [ -n "$reason" ]; then
		echo "skipped: $reason"
		continue
	fi
	# READ APART FROM THE LOOP, where a failed read would be no prepares at all.
	names=$(lookup "$prepare_steps" "$id") || fail "step $n $id: could not read its prepares"
	for name in $names; do
		echo "prepare $name"
		"prepare_${name//-/_}" || fail "step $n $id: prepare $name failed"
	done

	case "$kind" in
	file)
		destination=$(jq -r .destination <<<"$step")
		if [ "$(jq -r '.download // false' <<<"$step")" = true ]; then
			while IFS= read -r source; do
				target copy-out "$source" "$BILLET_RI_OUT" || fail "step $n $id: copy $source out failed"
			done < <(jq -r '.sources[]' <<<"$step")
			continue
		fi
		while IFS= read -r source; do
			# RESOLVED APART FROM THE COPY: a refusal inside a command substitution
			# ends only the substitution, and the copy would run with no source.
			path=$(source_path "$source") || fail "step $n $id: $source has no source here"
			target copy-in "$path" "$destination" ||
				fail "step $n $id: copy $source to $destination failed"
		done < <(jq -r '.sources[]' <<<"$step")
		;;
	shell)
		pause "$(jq -r '.pause_before // ""' <<<"$step")"
		# A REBOOT IS THE DRIVER'S, because the template's inline `sudo reboot` drops
		# the connection it runs over and only the driver knows how to wait for the
		# target to come back.
		if [ "$(jq -r '.reboots // false' <<<"$step")" = true ]; then
			# THE NEXT STEP TRAVELS WITH THE REBOOT, for a driver whose reboot ends
			# this process and resumes the build at the next boot. Only the driver
			# needs it, so it is set on the driver's own command.
			BILLET_RI_NEXT_STEP=$((n + 1)) "$BILLET_RI_TARGET" reboot </dev/null ||
				fail "step $n $id: the target did not come back from its reboot"
			continue
		fi

		script=$staging/$n
		# READ APART FROM THE BRANCH, where a failed read would run the upstream script.
		replacement=$(lookup "$replaced" "$id") || fail "step $n $id: could not read its replacement"
		if [ -n "$replacement" ]; then
			echo "replaced by replacements/$replacement"
			cp "$dir/replacements/$replacement" "$script"
		elif [ "$(jq -r '.script // ""' <<<"$step")" != "" ]; then
			path=$(source_path "$(jq -r .script <<<"$step")") || fail "step $n $id: its script has no source here"
			cp "$path" "$script"
		else
			# INLINE COMMANDS AS PACKER RUNS THEM: one script, stopping at the first
			# command that fails.
			{
				echo '#!/bin/sh -e'
				jq -r '.inline[]' <<<"$step"
			} >"$script"
		fi
		chmod 0755 "$script"
		remote=/var/tmp/billet-ri/$n
		target copy-in "$script" "$remote" || fail "step $n $id: could not stage the script"

		# THE TEMPLATE'S ENVIRONMENT, passed through env(1) as Packer's {{ .Vars }}
		# does, with the build's image version filled in.
		env=(env)
		while IFS= read -r pair; do
			env+=("${pair//@image_version@/$BILLET_RI_IMAGE_VERSION}")
		done < <(jq -r '(.env // {}) | to_entries[] | "\(.key)=\(.value)"' <<<"$step")

		execute=$(jq -r .execute <<<"$step")
		# ROOT'S STEPS ASK GITHUB'S API WITH THE TOKEN while it is staged. A step run as
		# runner never does, and the credential leaves the target before the first:
		# the template gives runner passwordless sudo, and runs a downloaded installer
		# as it.
		with=("$with_environment")
		[ -z "$github_staged" ] || with+=("--curl-home=$github_dir")
		case "$execute" in
		root) command=("${with[@]}" "${env[@]}" "$remote") ;;
		root-pwsh) command=("${with[@]}" "${env[@]}" pwsh -f "$remote") ;;
		user)
			forget_github_credentials ||
				fail "step $n $id: could not remove the GitHub API credential before a step run as runner"
			command=(runuser -u runner -- "$with_environment" "${env[@]}" "$remote")
			;;
		*) fail "step $n $id: an execute kind the runner does not know: $execute" ;;
		esac
		# A RETRIED STEP RUNS AGAIN ONLY FROM WHERE IT STARTED. Its difference says why
		# what it writes may be written twice; /etc/environment is the one file a
		# step appends to, so an attempt that changed it and then failed is not run
		# again, and one whose /etc/environment cannot be read is not either.
		#
		# ONE BASELINE, TAKEN BEFORE THE FIRST ATTEMPT, and asked again just before each
		# retry as well as just after the failure: a driver that lost its attempt may
		# not have ended it, and what it writes in the wait is seen before the next.
		retried=$(lookup "$retries" "$id") || fail "step $n $id: could not read whether it is retried"
		attempts=1
		[ -z "$retried" ] || attempts=3
		attempt=1
		baseline=""
		if [ "$attempts" -gt 1 ]; then
			baseline=$(environment_digest) ||
				fail "step $n $id: could not read /etc/environment before an attempt it may retry"
		fi
		while :; do
			status=0
			target exec "${command[@]}" || status=$?
			[ "$status" -ne 0 ] || break
			[ "$attempts" -gt 1 ] || fail "step $n $id failed with status $status"
			[ "$attempt" -lt "$attempts" ] ||
				fail "step $n $id failed with status $status on each of its $attempts attempts"
			now=$(environment_digest) ||
				fail "step $n $id failed with status $status, and /etc/environment could not be read to tell whether a retry starts where it did"
			[ "$now" = "$baseline" ] ||
				fail "step $n $id failed with status $status after changing /etc/environment, so a retry would not start where this attempt did"
			echo "step $n $id failed with status $status on attempt $attempt of $attempts; retrying"
			sleep "$retry_wait"
			now=$(environment_digest) ||
				fail "step $n $id: /etc/environment could not be read before its retry"
			[ "$now" = "$baseline" ] ||
				fail "step $n $id: /etc/environment changed while its retry waited, so an attempt may still be running"
			attempt=$((attempt + 1))
		done
		;;
	*) fail "step $n $id: a kind the runner does not know: $kind" ;;
	esac
done 3< <(jq -c '.[]' "$plan")

# EVERY STEP WAS REACHED, which is what "the template ran" means.
[ "$n" -eq "$total" ] || fail "reached $n of the plan's $total steps"

# THE TOKEN GOES WITH THE TEMPLATE, if a template with no step run as runner left
# it: whatever the target runs next asks nothing of GitHub's API.
forget_github_credentials || fail "could not remove the GitHub API credential from $github_dir"

# THE GRUB STAND-IN REMOVES ITSELF WHEN CALLED, so one still present means the
# step it was placed for no longer calls update-grub and the image would ship it.
# Asked of the image after the last step, whatever the placement test concluded.
# The verdict is the exit status: 0 present, 1 absent, anything else a fault.
if target exec sh -c '[ -e /usr/sbin/update-grub ] || [ -L /usr/sbin/update-grub ] || exit 1; grep -qF billet-update-grub-stand-in /usr/sbin/update-grub'; then
	fail "the update-grub stand-in is still in the image: the step it was placed for never called it"
else
	status=$?
	[ "$status" -eq 1 ] || fail "could not check the image for the update-grub stand-in (status $status)"
fi

echo "ran $total steps of GitHub's template"

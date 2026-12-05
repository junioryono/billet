#!/usr/bin/env bash
# Decides which job families of CI a change needs. It prints one line per family,
# `<family>=true` or `<family>=false`, in a form written straight to
# $GITHUB_OUTPUT, plus `schema=2`; the reason goes to stderr.
#
# ANYTHING IT CANNOT ESTABLISH SELECTS EVERY FAMILY. A push, a checkout that is
# not a pull request's merge commit, a git command that fails, an empty change,
# a record this script cannot read, a mode change, a symlink, a submodule and a
# path no rule below names all select everything: skipping a job on a guess is
# a green check over an untested tree, and running one too many costs only time.
#
# EACH RULE IS A SAFE SUPERSET OF WHAT A FAMILY READS, derived from the jobs'
# steps, the scripts they run and the Go closures of what they build,
# not from names. A family is skipped only when no changed path can reach it.
# A path may select several families; a path no rule names selects all of them.
# The jobs that always run (changes, test, release-config, docs) are not
# families: test in particular reads scripts, actions, workflows, docs, Ansible,
# Terraform and source text, so every path is still exercised somewhere.
#
# DOCUMENTATION IS A LIST OF FILE KINDS, NOT A LIST OF DIRECTORIES. A Go file
# under docs/ is compiled by the suite and checked only by lint, so docs/ counts
# only for what the Sphinx build reads; LICENSE and the root README.md are
# package inputs (.goreleaser.yaml).
#
# The pull request is read from its merge commit (actions/checkout's default for
# pull_request), whose first parent is the base branch's tip, so HEAD^1..HEAD is
# exactly what merging would change. --no-renames lists both sides of a rename:
# with rename detection, moving a file out of cmd/ would be judged by its
# destination alone.
set -euo pipefail

families=(host_lifecycle postgres postgres_command postgres_retirement package_lifecycle
	terraform terraform_consumer_floor terraform_lint replay lint)

# The selected families, space-delimited with a space at each end, so membership
# is one exact-word match. Not an associative array: a Mac's bash is 3.2.
selected=" "

is_selected() {
	case "$selected" in *" $1 "*) return 0 ;; *) return 1 ;; esac
}

select_families() {
	local f
	for f in "$@"; do
		is_selected "$f" || selected="$selected$f "
	done
}

emit() {
	local f
	printf 'schema=2\n'
	for f in "${families[@]}"; do
		if is_selected "$f"; then printf '%s=true\n' "$f"; else printf '%s=false\n' "$f"; fi
	done
}

# everything selects every family and ends the decision.
everything() {
	select_families "${families[@]}"
	emit
	printf 'ci-scope: every family: %s\n' "$1" >&2
	exit 0
}

is_documentation() {
	case "$1" in
	docs/*.go) return 1 ;;
	docs/*.md | docs/*.rst | docs/*.css | docs/*.html | docs/*.txt | docs/*.png | docs/*.svg | docs/*.jpg) return 0 ;;
	docs/conf.py) return 0 ;;
	.claude/*.md | CLAUDE.md) return 0 ;;
	# NAMED, NOT */CLAUDE.md: a CLAUDE.md is an input where something reads every
	# file in its directory (the collection's build hashes each file it packs, and
	# a migration directory refuses any file it does not expect), so each nested
	# one is listed only after checking that nothing reads it.
	internal/state/CLAUDE.md | internal/alloc/CLAUDE.md | internal/server/CLAUDE.md | \
		internal/nodeplane/CLAUDE.md | internal/node/CLAUDE.md | internal/provider/CLAUDE.md | \
		cmd/billet/CLAUDE.md | internal/ops/host/CLAUDE.md | deploy/CLAUDE.md | terraform/CLAUDE.md) return 0 ;;
	*) return 1 ;;
	esac
}

# The packages the replay harness builds and runs (go list -deps of
# internal/replay's tests), with their embedded assets and testdata;
# TestCIScopeReplayRuleCoversTheReplayClosure holds this list to that closure.
# Every provider and store is in it, because internal/app builds every backend
# for the node role, so a new asset or testdata directory under either is
# included rather than silently left out.
is_replay_input() {
	case "$1" in
	internal/provider/* | internal/store/*) return 0 ;;
	# The EC2 provider embeds this script's text for the image's guest caches.
	scripts/build-guest-image.sh) return 0 ;;
	internal/agentauth/* | internal/alerts/* | internal/alloc/* | internal/api/* | internal/app/* | internal/appevent/* | internal/application/* | internal/awscreds/* | internal/awsjson/* | internal/awskms/* | \
		internal/cloudenergy/* | internal/edge/* | internal/humanize/* | internal/jobrecord/* | internal/oidc/* | \
		internal/webauth/* | internal/websocket/* | internal/mcp/* | \
		internal/awsquota/* | internal/awss3/* | internal/awssig/* | internal/awsssm/* | internal/awssts/* | internal/awsefs/* | internal/efshome/* | internal/efstunnel/* | internal/config/* | \
		internal/deploymentid/* | internal/dispatch/* | internal/durablefile/* | \
		internal/endpoint/* | internal/fakeactions/* | internal/flightrecorder/* | internal/github/* | internal/guestassets/* | \
		internal/browser/* | internal/browserctl/* | internal/schedule/* | internal/schedulectl/* | internal/guestattach/* | internal/guestbrowser/* | internal/guesthold/* | internal/guestreport/* | internal/joblog/* | internal/peercred/* | internal/relay/* | \
		internal/awsidentity/* | internal/containerimage/* | internal/egress/* | internal/hostauthority/* | internal/hostsource/* | internal/hosttype/* | internal/imageaccept/* | internal/jobtrace/* | internal/lifeops/* | \
		internal/importcheck/* | internal/lease/* | internal/macoslimit/* | internal/metrics/* | internal/notices/* | \
		internal/node/* | internal/nodeapi/* | internal/nodeclient/* | internal/nodeending/* | internal/nodeplane/* | \
		internal/pool/* | internal/joinconsole/* | internal/releaseproof/* | internal/power/* | internal/psi/* | internal/drivewear/* | internal/imagesource/* | internal/provenance/* | internal/regularfile/* | internal/releasesource/* | \
		internal/replay/* | internal/retirement/* | internal/runnerimages/* | internal/runnerrelease/* | \
		internal/rollout/* | internal/hostupgrade/* | internal/upgradeclaim/* | internal/scaleset/* | internal/server/* | internal/sshattach/* | internal/state/* | internal/supervise/* | \
		internal/thinpool/* | internal/thinroot/* | \
		internal/tokenbroker/* | internal/usage/* | internal/version/* | internal/wallmeter/* | internal/wirecert/* | internal/wireshare/* | \
		internal/workspace/* | internal/workspacectl/* | internal/thinpool/* | internal/thinroot/* | internal/workspacenet/* | \
		internal/sealing/* | internal/workspacesecret/* | internal/onepassword/* | internal/guestsecrets/* | internal/guestcheckout/* | internal/guestclone/* | internal/guestagentstate/* | internal/deployarchive/* | internal/goldenspec/* | \
		internal/contextstore/* | sdk/live-view/*) return 0 ;;
	# internal/lifeops embeds the units and plists, so the harness builds deploy.
	deploy/*) return 0 ;;
	# And the EC2 provider builds the top of scripts/, for the AMI's build it
	# embeds. Not its tests or the packages below it, which the harness never
	# builds, and not what it embeds, which the simulated backend never runs.
	scripts/*_test.go | scripts/*/*) return 1 ;;
	scripts/*.go) return 0 ;;
	*) return 1 ;;
	esac
}

# classify selects the families one path reaches, or returns 1 when no rule
# names the path, which the caller turns into every family.
classify() {
	local p=$1

	# Global: what drives the jobs themselves, and the module graph.
	case "$p" in
	# The gate scripts are what every family's steps run; .github/ holds the
	# workflows and the pinned tool versions.
	.github/* | scripts/gates/* | sqlc.yaml | go.mod | go.sum | go.work | go.work.sum | \
		*/go.mod | */go.sum | */go.work | */go.work.sum | scripts/ci-scope.sh)
		select_families "${families[@]}"
		return 0
		;;
	esac

	if is_documentation "$p"; then
		return 0
	fi

	local known=1

	case "$p" in
	*.go)
		known=0
		select_families lint
		# The PostgreSQL suite's raw-SQL walk reads every non-test Go file.
		case "$p" in *_test.go) ;; *) select_families postgres ;; esac
		;;
	esac

	# sdk/ is Go the binary embeds (the live view's page and scripts, #1026), and the
	# JavaScript beside it the suite runs: everything that builds billet reads it.
	case "$p" in
	cmd/* | internal/* | deploy/* | sdk/* | scripts/build-guest-image.sh)
		known=0
		select_families host_lifecycle postgres_command postgres_retirement package_lifecycle terraform lint
		;;
	esac

	# What test-postgres runs, tests included: the ledger backend, the capacity
	# suite, the archive's PostgreSQL dump and its client, and the restore
	# rehearsal it runs against a real server.
	case "$p" in
	internal/alloc/* | internal/config/* | internal/deploymentid/* | internal/regularfile/* | \
		internal/state/* | internal/version/* | internal/deployarchive/* | internal/pgdump/* | \
		internal/e2e/restore_test.go)
		known=0
		select_families postgres
		;;
	esac

	if is_replay_input "$p"; then
		known=0
		select_families replay
	fi

	case "$p" in
	ansible_collections/*)
		known=0
		select_families host_lifecycle postgres_command postgres_retirement
		;;
	scripts/check-retirement-shards.py)
		known=0
		select_families host_lifecycle postgres_retirement
		;;
	.goreleaser.yaml | README.md | LICENSE | billet.example.yaml | \
		scripts/test-package-lifecycle.sh | scripts/test-restore-rehearsal.sh | scripts/restore-rehearsal.sh | \
		scripts/test-postgres-restore-rehearsal.sh | scripts/postgres-restore-rehearsal.sh | \
		scripts/test-unit-sandboxes.sh | scripts/unit-sandboxes.sh)
		known=0
		select_families package_lifecycle
		;;
	# THE MANIFEST WRITER is the release's, and the host role's provenance gate
	# writes its test release's manifest with it (scripts/gates/scenario.sh provenance-check).
	scripts/mkreleasemanifest/*)
		known=0
		select_families package_lifecycle host_lifecycle
		;;
	terraform/*)
		known=0
		select_families terraform terraform_lint
		case "$p" in terraform/modules/billet/*) select_families terraform_consumer_floor ;; esac
		;;
	scripts/hybrid-root-check.sh)
		known=0
		select_families terraform
		;;
	# The runner-usage sampler runs in gate-binaries and every host-lifecycle group.
	scripts/ci-usage.sh)
		known=0
		select_families host_lifecycle
		;;
	tools/lint/* | .golangci.yml)
		known=0
		select_families lint
		;;
	# Read only by the jobs that always run: test executes and inspects these,
	# and release-config reads the module sources.
	actions/* | scripts/*_test.go | scripts/testdata/* | scripts/install.sh | \
		.claude/settings.json | .claude/hooks/* | \
		scripts/check-guest-image.sh | scripts/boot-guest-image.sh | scripts/check-module-sources.sh | \
		scripts/release-ref.sh | scripts/release-contents.sh | scripts/plan-release.sh | \
		scripts/run-runner-images.sh | scripts/runner-images/* | \
		scripts/known-answer-job.sh | scripts/power-log.sh | scripts/power-summary.sh | scripts/verify-changed.sh | scripts/verify-readers.tsv | \
		scripts/knownanswer/testdata/*)
		known=0
		;;
	esac

	return "$known"
}

# CI_SCOPE_PATH classifies one path and nothing else, for the tests that hold a
# rule to what it must cover. The workflow never sets it.
if [ -n "${CI_SCOPE_PATH:-}" ]; then
	if ! classify "$CI_SCOPE_PATH"; then
		everything "no rule names $CI_SCOPE_PATH"
	fi
	emit
	exit 0
fi

if [ "${CI_EVENT:-}" != pull_request ]; then
	everything "event '${CI_EVENT:-}' is not a pull request"
fi

if ! git rev-parse --verify --quiet HEAD^2 >/dev/null; then
	everything "HEAD is not a merge commit, so its change cannot be read from HEAD^1"
fi

list=$(mktemp)
trap 'rm -f "$list"' EXIT

# --raw -z prints, per path, ":<old mode> <new mode> <old id> <new id> <status>"
# then the path, each NUL-terminated.
if ! git diff --no-renames --raw -z HEAD^1 HEAD >"$list"; then
	everything "git diff HEAD^1 HEAD failed"
fi

# EVERY RECORD MUST BE WHOLE. A header without its path, a path without its
# terminator or a header of any other shape is output this script cannot read,
# and what it cannot read selects everything: a loop that simply stopped there
# would have judged only the records before it.
record='^:([0-7]{6}) ([0-7]{6}) [0-9a-f]+ [0-9a-f]+ [ADMTUX]$'
count=0
docs_only=true
while :; do
	meta=
	if ! IFS= read -r -d '' meta; then
		if [ -z "$meta" ]; then
			break
		fi
		everything "git diff's output ends inside a record header"
	fi
	path=
	if ! IFS= read -r -d '' path; then
		everything "a git diff record has no terminated path"
	fi
	if ! [[ $meta =~ $record ]]; then
		everything "git diff printed a record this script cannot read: $meta"
	fi
	old_mode=${BASH_REMATCH[1]}
	new_mode=${BASH_REMATCH[2]}
	count=$((count + 1))

	# A symlink or a submodule on either side, or any mode transition, is not a
	# change this script can scope: an executable bit can turn a data file into
	# something a job runs.
	case "$old_mode $new_mode" in
	*120000* | *160000*) everything "$path is a symlink or a submodule ($old_mode -> $new_mode)" ;;
	esac
	if [ "$old_mode" != 000000 ] && [ "$new_mode" != 000000 ] && [ "$old_mode" != "$new_mode" ]; then
		everything "$path changes mode ($old_mode -> $new_mode)"
	fi
	# Documentation must also be a regular, non-executable file.
	if is_documentation "$path"; then
		case "$old_mode $new_mode" in
		"100644 100644" | "000000 100644" | "100644 000000") ;;
		*) everything "$path is documentation-shaped but not a regular file ($old_mode -> $new_mode)" ;;
		esac
	else
		docs_only=false
	fi

	if ! classify "$path"; then
		everything "no rule names $path"
	fi
done <"$list"

if [ "$count" -eq 0 ]; then
	everything "the change lists no paths"
fi

emit
if $docs_only; then
	printf 'ci-scope: all %d paths are documentation; no family\n' "$count" >&2
else
	chosen=$(printf '%s' "$selected" | sed -e 's/^ *//' -e 's/ *$//')
	printf 'ci-scope: %d paths select: %s\n' "$count" "${chosen:-no family}" >&2
fi

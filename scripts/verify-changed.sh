#!/usr/bin/env bash
# verify-changed.sh: check what this checkout changed, and nothing else.
#
# scripts/gates/verify.sh runs it, under the machine-wide lock. It is the local
# check while working; CI runs the full gate (scripts/gates/check.sh's steps, the
# race suite, the linux lint pass, billet's own
# analyzers, the cross builds, PostgreSQL, the docs and terraform jobs) on every
# push. A full gate on a shared Mac is what starved one into a kernel panic on
# 2026-10-15, so this checks the changed packages and leaves the tree to CI.
#
# WHAT CHANGED is everything between the merge base with the base ref
# (VERIFY_BASE, default origin/main) and the working tree: commits on this
# branch, staged and unstaged edits, and untracked files git does not ignore. A
# merge base that cannot be found is could-not-tell, never "nothing changed":
# the script says so and exits 2.
#
# WHAT IT RUNS, for the module each changed package belongs to:
#   - gofmt -s -l on every changed .go file;
#   - go build ./... once any package of the module changed;
#   - go mod tidy -diff when go.mod or go.sum changed;
#   - go vet and go test on the changed packages: a package is the directory of
#     a changed .go file, or the nearest directory above a changed non-Go file
#     that holds Go files (an embedded asset, a script a test executes), with
#     any testdata component cut off first, because the go tool ignores
#     testdata. .claude/ and .github/ are read by the tests in
#     scripts/, so they select it; a directory's CLAUDE.md or AGENTS.md selects
#     nothing. A changed non-Go file also selects every package that embeds it
#     and each package that imports one of those, read from `go list` for darwin
#     and for linux (#1161: internal/provider/ec2 reads build-guest-image.sh
#     through package scripts, which embeds it); and any changed path selects
#     what scripts/verify-readers.tsv says reads it by a path, which the go tool
#     cannot see. An importer's importers are CI's: for an embedded unit file
#     they are 52 of the module's 160 packages (measured 2026-12-02). go test
#     runs without -race, with the
#     ordinary test cache, at -p 2 and GOMAXPROCS=4: -race made internal/alloc
#     21 times slower (23 s against 491 s, measured 2026-10-15);
#   - golangci-lint on the changed packages of the root module, for this
#     platform, with --allow-serial-runners because its lock is machine-wide and
#     a second run without it fails rather than waits. Packages, never files: a
#     single file is type-checked without the rest of its package (22 bogus
#     `undefined` errors on one file, measured 2026-10-15);
#   - billetlint's forksafe on the same packages, for darwin/arm64 and
#     linux/amd64 as lint-custom.sh does, built from this checkout's tools/lint
#     through Go's build cache: every session admin-merges, and a bare executable
#     write in a test is a flake nothing else here would name.
# A changed docs/ file runs scripts/gates/docs.sh when sphinx-build is on PATH (15 s and
# 150 MB, measured 2026-10-15) and otherwise says CI's docs job runs it. A
# changed .tf file runs `terraform fmt -check` on it when terraform is on PATH
# and names the terraform gates CI runs.
#
# --select-for PATH... checks nothing: it prints, for the paths given (relative
# to the checkout's root) rather than for what changed, one line for each
# package a path selects and the rule that selected it, and exits 0, or 2 when
# the selection could not be read. scripts/verify_readers_test.go asks it.
#
# Exit status: 0 when every check that ran passed, 1 when one failed, 2 when the
# change could not be read. A required tool that is missing is a failure. Every
# step runs even after an earlier one failed, so one run reports everything.

set -uo pipefail

say() {
	printf 'verify: %s\n' "$*"
}

cannot_tell() {
	printf 'verify: could not tell what changed: %s\n' "$*" >&2
	exit 2
}

select_only=0
select_paths=()
if [ "${1-}" = --select-for ]; then
	shift
	if [ "$#" -eq 0 ]; then
		cannot_tell "--select-for names no path"
	fi
	select_only=1
	select_paths=("$@")
elif [ "$#" -gt 0 ]; then
	cannot_tell "unknown arguments: $* (the one option is --select-for PATH...)"
fi

if ! root=$(git rev-parse --show-toplevel 2>/dev/null); then
	cannot_tell "this is not a git checkout"
fi
if ! cd "$root"; then
	cannot_tell "could not enter $root"
fi

base_ref=${VERIFY_BASE:-origin/main}
base=
if [ "$select_only" -eq 0 ] && ! base=$(git merge-base "$base_ref" HEAD 2>/dev/null); then
	cannot_tell "no merge base between $base_ref and HEAD; run \`git fetch origin main\`, or name the base in VERIFY_BASE"
fi

# ONE PRIVATE DIRECTORY for the run's files, so no name in it is one another
# process could claim first. ABSOLUTE, because billetlint is built from inside
# tools/lint: a relative TMPDIR would put the binary in the checkout, where the
# trap below never looks.
if ! work=$(mktemp -d "${TMPDIR:-/tmp}/verify-changed.XXXXXX"); then
	cannot_tell "could not make a temporary directory"
fi
trap 'rm -rf "$work"' EXIT
if ! work=$(CDPATH='' cd -- "$work" && pwd -P); then
	cannot_tell "could not resolve the temporary directory"
fi
list=$work/changed
sorted=$work/changed.sorted

if [ "$select_only" -eq 1 ]; then
	: >"$list"
	for path in "${select_paths[@]}"; do
		printf '%s\0' "${path#./}" >>"$list"
	done
# --no-renames lists both sides of a rename, so a file moved out of a package
# still selects the package it left.
elif ! git diff --name-only -z --no-renames "$base" -- >"$list"; then
	cannot_tell "git diff against $base failed"
elif ! git ls-files --others --exclude-standard -z >>"$list"; then
	cannot_tell "git ls-files could not list the untracked files"
fi
# Sorted into a file of its own, with its status read, rather than through a
# process substitution whose failure would read as an empty change.
if ! LC_ALL=C sort -zu "$list" >"$sorted"; then
	cannot_tell "could not sort the changed paths"
fi

: "${GOMAXPROCS:=4}"
export GOMAXPROCS

failed=()
fail() {
	failed+=("$1")
}

# run DESCRIPTION COMMAND [ARG...] prints the command, runs it and records a
# failure under DESCRIPTION.
run() {
	local what=$1
	shift
	printf 'verify: $ %s\n' "$*"
	if ! "$@"; then
		fail "$what"
	fi
}

# Sets, as newline-free arrays: membership is a linear scan, because a Mac's
# bash 3.2 has no associative arrays.
contains() {
	local needle=$1 item
	shift
	for item in "$@"; do
		[ "$item" = "$needle" ] && return 0
	done
	return 1
}

has_go() {
	local f
	for f in "$1"/*.go; do
		[ -e "$f" ] && return 0
	done
	return 1
}

# outside_testdata DIR prints DIR with everything from its first testdata
# component cut off.
outside_testdata() {
	local d=$1
	case "$d" in
	testdata | testdata/*)
		printf '.'
		return
		;;
	esac
	d="$d/"
	d=${d%%/testdata/*}
	printf '%s' "${d%/}"
}

# module_of DIR prints the nearest directory at or above DIR holding a go.mod.
module_of() {
	local d=$1
	while :; do
		if [ -f "$d/go.mod" ]; then
			printf '%s' "$d"
			return 0
		fi
		[ "$d" = . ] && return 1
		d=$(dirname "$d")
	done
}

# billetlint_binary builds billetlint from this checkout's tools/lint into the
# run's own directory and prints its path, and only its path: everything it says
# goes to stderr.
#
# EVERY RUN, THROUGH GO'S BUILD CACHE. That cache keys a build by every input it
# reads (sources, the toolchain, GOFLAGS), so an unchanged analyzer is a link of
# about two seconds (measured 2026-12-01) and an edited one, committed or not, is
# never answered with a stale binary. A cache of our own keyed by a hash of the
# file list missed inputs four ways in review. Built for this host, whatever
# GOOS the caller exported, and from tools/lint by its absolute path, never
# through CDPATH.
billetlint_binary() {
	if [ ! -f "$root/tools/lint/go.mod" ]; then
		say "tools/lint/go.mod is missing, so billetlint cannot be built" >&2
		return 1
	fi

	# FOR THIS HOST BY NAME: unsetting GOOS would still leave one `go env -w`
	# saved. TMPDIR is the run's own, absolute, since a relative one breaks once
	# the build is inside tools/lint.
	local host
	if ! host=$(go env GOHOSTOS GOHOSTARCH) || [ -z "$host" ]; then
		say "could not read this host's GOOS and GOARCH from go env" >&2
		return 1
	fi

	say "building billetlint from tools/lint" >&2
	if ! (CDPATH='' cd -- "$root/tools/lint" &&
		GOOS=${host%%$'\n'*} GOARCH=${host#*$'\n'} TMPDIR=$work \
			go build -o "$work/billetlint" ./cmd/billetlint) >&2; then
		return 1
	fi

	printf '%s' "$work/billetlint"
}

go_files=()
pkg_dirs=()
pkg_why=()
mod_changed=()
build_only=()
docs_files=()
tf_files=()
notes=()

# add_pkg DIR WHY PATH selects the package in DIR for the changed PATH, and under
# --select-for says so.
add_pkg() {
	local dir=$1 why=$2 path=$3
	if [ "$select_only" -eq 1 ]; then
		printf 'verify: select: %s -> %s (%s)\n' "$path" "$dir" "$why"
	fi
	if contains "$dir" ${pkg_dirs[@]+"${pkg_dirs[@]}"}; then
		return
	fi
	pkg_dirs+=("$dir")
	pkg_why+=("$why")
}

# The changed files that are not Go, which a package may embed or read by a path.
# Go source another package's test reads is tested in its own package, and by CI.
embed_paths=()

count=0
while IFS= read -r -d '' path; do
	count=$((count + 1))
	dir=$(outside_testdata "$(dirname "$path")")

	case "$path" in
	CLAUDE.md | */CLAUDE.md | AGENTS.md | */AGENTS.md | *.go) ;;
	*) embed_paths+=("$path") ;;
	esac

	case "$path" in
	go.mod | go.sum | */go.mod | */go.sum)
		mdir=$(dirname "$path")
		if ! contains "$mdir" ${mod_changed[@]+"${mod_changed[@]}"}; then
			mod_changed+=("$mdir")
		fi
		continue
		;;
	*.go)
		if [ -f "$path" ]; then
			go_files+=("$path")
		fi
		if has_go "$dir"; then
			add_pkg "$dir" "$path changed" "$path"
		else
			# A package that is gone still has importers to build.
			notes+=("$dir holds no Go file any more; go build ./... covers what imported it")
			if m=$(module_of "$dir"); then
				contains "$m" ${mod_changed[@]+"${mod_changed[@]}"} ||
					contains "$m" ${build_only[@]+"${build_only[@]}"} || build_only+=("$m")
			fi
		fi
		continue
		;;
	esac

	case "$path" in
	docs/*) docs_files+=("$path") ;;
	esac
	case "$path" in
	*.tf | *.tfvars | *.tftest.hcl) tf_files+=("$path") ;;
	esac
	case "$path" in
	CLAUDE.md | */CLAUDE.md | AGENTS.md | */AGENTS.md)
		# Instructions for a session, which no package reads.
		continue
		;;
	.claude/* | .github/*)
		if has_go scripts; then
			add_pkg scripts "$path changed, and scripts/ tests what it says" "$path"
		fi
		continue
		;;
	esac

	# The nearest directory holding Go files reads this file, if any does.
	d=$dir
	while [ "$d" != . ]; do
		if has_go "$d"; then
			add_pkg "$d" "$path changed beside it" "$path"
			break
		fi
		d=$(dirname "$d")
	done
done <"$sorted"

if [ "$count" -eq 0 ]; then
	say "nothing changed against $base_ref ($base); nothing to verify"
	exit 0
fi
if [ "$select_only" -eq 0 ]; then
	say "changed paths: $count, against $base_ref ($base); Go runs with GOMAXPROCS=$GOMAXPROCS"
fi

# WHAT READS A CHANGED FILE BY A PATH, as scripts/verify-readers.tsv declares it:
# a test that reads ../../scripts/build-guest-image.sh is invisible to the go tool.
# Each line is a path, or a directory ending in /, a tab, and the directory of the
# package that reads it. scripts/verify_readers_test.go holds the file to every
# literal path a Go file in the module reads outside its own package.
readers_map=scripts/verify-readers.tsv
if [ "${#embed_paths[@]}" -gt 0 ] && [ -f "$readers_map" ]; then
	printf '%s\n' "${embed_paths[@]}" >"$work/read-paths"
	if ! awk -F '\t' '
		NR == FNR {
			if ($0 ~ /^[ \t]*(#|$)/) next
			if (NF != 2 || $1 == "" || $2 == "") { print "BAD\t" FNR; next }
			n++; key[n] = $1; reader[n] = $2
			next
		}
		{
			for (i = 1; i <= n; i++) {
				k = key[i]
				if ($0 == k || (substr(k, length(k)) == "/" && index($0, k) == 1)) print $0 "\t" reader[i]
			}
		}' "$readers_map" "$work/read-paths" >"$work/readers"; then
		cannot_tell "could not read $readers_map"
	fi
	while IFS=$'\t' read -r path reader; do
		if [ "$path" = BAD ]; then
			say "$readers_map line $reader is not a path, a tab and a package directory"
			fail "$readers_map (line $reader)"
		elif has_go "$reader"; then
			add_pkg "$reader" "$path is read by a path ($readers_map)" "$path"
		else
			say "$readers_map names $reader as reading $path, and $reader holds no Go file"
			fail "$readers_map (names $reader)"
		fi
	done <"$work/readers"
fi

# WHAT EMBEDS A CHANGED FILE, AND WHAT IMPORTS THAT, read from the go tool for
# both platforms billet builds (a file behind a linux tag imports and embeds too).
# A listing that fails is could-not-tell, never "nothing embeds it". The
# importers' own importers are CI's.
embed_modules=()
for path in ${embed_paths[@]+"${embed_paths[@]}"}; do
	if m=$(module_of "$(dirname "$path")"); then
		contains "$m" ${embed_modules[@]+"${embed_modules[@]}"} || embed_modules+=("$m")
	fi
done
listing='{{.ImportPath}}{{"\t"}}{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}{{"\t"}}{{join .EmbedFiles " "}} {{join .TestEmbedFiles " "}} {{join .XTestEmbedFiles " "}}'
for m in ${embed_modules[@]+"${embed_modules[@]}"}; do
	label=$m
	[ "$m" = . ] && label="the root module"
	if ! modpath=$(cd "$m" && go list -m -f '{{.Path}}') || [ -z "$modpath" ]; then
		say "$label: go list -m could not name the module, so what embeds its changed files is not known"
		fail "$label: what embeds the changed files"
		continue
	fi
	: >"$work/listing"
	listed=1
	for goos in darwin linux; do
		if ! (cd "$m" && GOOS=$goos go list -e -f "$listing" ./... >>"$work/listing"); then
			listed=0
		fi
	done
	if [ "$listed" -eq 0 ]; then
		say "$label: go list could not list the packages, so what embeds its changed files is not known"
		fail "$label: what embeds the changed files"
		continue
	fi
	printf '%s\n' "${embed_paths[@]}" >"$work/embed-paths"
	if ! awk -F '\t' -v mod="$modpath" -v mdir="$m" '
		function dirof(ip, rest) {
			if (ip == mod) return mdir
			rest = substr(ip, length(mod) + 2)
			return mdir == "." ? rest : mdir "/" rest
		}
		NR == FNR { want[$0] = 1; next }
		index($1, mod) != 1 || (length($1) > length(mod) && substr($1, length(mod) + 1, 1) != "/") { next }
		{
			dir[$1] = dirof($1)
			imports[$1] = imports[$1] " " $2 " "
			ne = split($3, e, " ")
			for (i = 1; i <= ne; i++) {
				full = dir[$1] == "." ? e[i] : dir[$1] "/" e[i]
				if (full in want && !((full, $1) in embeds)) {
					embeds[full, $1] = 1
					list[full] = list[full] " " $1
				}
			}
		}
		END {
			for (full in list) {
				ne = split(list[full], by, " ")
				for (i = 1; i <= ne; i++) {
					print full "\t" dir[by[i]] "\tembeds it"
					for (p in dir) {
						if (p != by[i] && index(imports[p], " " by[i] " ") > 0) {
							print full "\t" dir[p] "\timports " dir[by[i]] ", which embeds it"
						}
					}
				}
			}
		}' "$work/embed-paths" "$work/listing" | LC_ALL=C sort -u >"$work/embedders"; then
		cannot_tell "could not read what go list said embeds the changed files"
	fi
	while IFS=$'\t' read -r path pkg rule; do
		add_pkg "$pkg" "$path changed, and $pkg $rule" "$path"
	done <"$work/embedders"
done

if [ "$select_only" -eq 1 ]; then
	if [ "${#failed[@]}" -gt 0 ]; then
		printf 'verify: could not tell what the paths select: %s\n' "${failed[*]}" >&2
		exit 2
	fi
	exit 0
fi

for note in ${notes[@]+"${notes[@]}"}; do
	say "$note"
done

if [ "${#go_files[@]}" -gt 0 ]; then
	say "gofmt: ${#go_files[@]} changed Go files"
	printf 'verify: $ gofmt -s -l <%d files>\n' "${#go_files[@]}"
	if ! unformatted=$(gofmt -s -l "${go_files[@]}"); then
		fail "gofmt could not read every changed file"
	fi
	if [ -n "$unformatted" ]; then
		printf 'verify: these files need gofmt -s:\n%s\n' "$unformatted"
		fail "gofmt"
	fi
fi

# THE TREE'S OWN INDEXES, which a change to any package can make wrong without
# touching scripts/: a package the replay harness now builds belongs in ci-scope.sh's
# replay rule, and a new fuzz target belongs in the nightly matrix. The two tests read
# the whole tree in about two seconds; #1034 and #1087 each broke main on one of them
# because only the changed package's tests ran here.
if [ "${#go_files[@]}" -gt 0 ] && ! contains scripts ${pkg_dirs[@]+"${pkg_dirs[@]}"}; then
	run "the tree's indexes" go test -count=1 \
		-run '^(TestCIScopeReplayRuleCoversTheReplayClosure|TestEveryFuzzTargetIsSearchedNightly)$' ./scripts
fi

# The modules to check: every one a changed package or a changed go.mod is in.
modules=()
for i in ${pkg_dirs[@]+"${!pkg_dirs[@]}"}; do
	if ! m=$(module_of "${pkg_dirs[$i]}"); then
		say "${pkg_dirs[$i]} is in no Go module; not checked"
		continue
	fi
	contains "$m" ${modules[@]+"${modules[@]}"} || modules+=("$m")
done
for m in ${mod_changed[@]+"${mod_changed[@]}"} ${build_only[@]+"${build_only[@]}"}; do
	contains "$m" ${modules[@]+"${modules[@]}"} || modules+=("$m")
done

for m in ${modules[@]+"${modules[@]}"}; do
	label=$m
	[ "$m" = . ] && label="the root module"

	pkgs=()
	for i in ${pkg_dirs[@]+"${!pkg_dirs[@]}"}; do
		d=${pkg_dirs[$i]}
		[ "$(module_of "$d")" = "$m" ] || continue
		if [ "$d" = "$m" ]; then
			rel=.
		elif [ "$m" = . ]; then
			rel=./$d
		else
			rel=./${d#"$m"/}
		fi
		pkgs+=("$rel")
		say "$label: $rel (${pkg_why[$i]})"
	done

	if ! (
		cd "$m" || exit 1
		ok=0
		say "$label: go build ./..."
		go build ./... || ok=1
		if contains "$m" ${mod_changed[@]+"${mod_changed[@]}"}; then
			say "$label: go.mod or go.sum changed, so go mod tidy -diff"
			go mod tidy -diff || ok=1
		fi
		exit "$ok"
	); then
		fail "$label: build or tidy"
	fi

	[ "${#pkgs[@]}" -gt 0 ] || continue

	if ! (cd "$m" && printf 'verify: $ go vet %s\n' "${pkgs[*]}" && go vet "${pkgs[@]}"); then
		fail "$label: go vet"
	fi
	if ! (cd "$m" && printf 'verify: $ go test -p 2 %s\n' "${pkgs[*]}" && go test -p 2 "${pkgs[@]}"); then
		fail "$label: go test"
	fi

	# golangci-lint runs for the root module, as scripts/gates/lint.sh does; tools/lint is
	# checked by its own tests and by billetlint in CI.
	# As lint.sh does: from the physical path, and never from a path holding glob
	# syntax, which depguard reads as a pattern so a rule could check no file.
	if [ "$m" = . ]; then
		if ! here=$(pwd -P); then
			fail "golangci-lint (could not read this directory)"
		elif case "$here" in *[][*?{}]*) true ;; *) false ;; esac then
			say "$here contains glob syntax ([ ] * ? { }), which depguard would read as a pattern; lint from a checkout whose path has none"
			fail "golangci-lint (checkout path)"
		elif command -v golangci-lint >/dev/null 2>&1; then
			run "golangci-lint" env PWD="$here" golangci-lint run --allow-serial-runners --concurrency=4 "${pkgs[@]}"
		else
			say "golangci-lint is not installed; scripts/gates/tools.sh installs the pinned version"
			fail "golangci-lint (not installed)"
		fi

		# billetlint's forksafe, for both platforms CI lints, because a test that
		# writes an executable bare is a flake on a later push and nothing here
		# would say so; the whole tree is lint-custom's, in CI.
		if billetlint=$(billetlint_binary); then
			for target in darwin/arm64 linux/amd64; do
				run "billetlint forksafe $target" env GOOS="${target%/*}" GOARCH="${target#*/}" \
					"$billetlint" -forksafe "${pkgs[@]}"
			done
		else
			fail "billetlint (could not build tools/lint)"
		fi
	fi
done

if [ "${#docs_files[@]}" -gt 0 ]; then
	say "docs/ changed (${#docs_files[@]} files); CI's docs job builds them with scripts/gates/docs.sh (Sphinx, warnings as errors)"
	if command -v sphinx-build >/dev/null 2>&1; then
		run "docs" scripts/gates/docs.sh
	else
		say "sphinx-build is not on PATH, so the docs build was NOT checked here (pip install -r docs/requirements.txt)"
	fi
fi

if [ "${#tf_files[@]}" -gt 0 ]; then
	say "terraform changed (${#tf_files[@]} files); CI runs scripts/gates/terraform.sh fmt, validate, test and classify, lambda-test.sh and hybrid-root-check.sh (terraform), terraform.sh lint and scan (terraform-lint), and the 1.9 consumer floor"
	existing=()
	for f in "${tf_files[@]}"; do
		case "$f" in
		*.tf | *.tfvars) [ -f "$f" ] && existing+=("$f") ;;
		esac
	done
	if [ "${#existing[@]}" -eq 0 ]; then
		:
	elif command -v terraform >/dev/null 2>&1; then
		run "terraform fmt" terraform fmt -check "${existing[@]}"
	else
		say "terraform is not on PATH, so terraform fmt was NOT checked here"
	fi
fi

say "not run here, run by CI on every push: the race suite with coverage, the linux lint pass, billetlint over the whole tree, the cross builds, PostgreSQL and the rehearsals"

if [ "${#failed[@]}" -gt 0 ]; then
	say "FAILED: ${failed[*]}"
	exit 1
fi
say "every check that ran passed"

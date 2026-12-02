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
#     nothing. A changed file that is not Go also selects every package that
#     embeds it, its tests' embeds included, and each package that imports one
#     of those and builds on this host, read from `go list -test` for this host,
#     darwin/arm64, linux/amd64 and linux/arm64 (#1161: internal/provider/ec2
#     reads build-guest-image.sh through package scripts, which embeds it); a
#     deleted file, every package whose embed pattern matches it or a
#     directory above it. Past
#     VERIFY_MAX_IMPORTERS (10) importers of one embedder, they are CI's, as are
#     an importer's importers: internal/state, which embeds the migrations, has
#     26, and an embedded unit file reaches 52 of the module's 160 packages
#     transitively (measured 2026-12-02). And it selects what
#     scripts/verify-readers.tsv says reads it by a path, which the go tool
#     cannot see; a session's instructions are never such a read, and a
#     checkout without the file is a failure. A listing that fails or names a
#     package error is could-not-tell. go test runs without -race, with the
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
# package a path selects and the rule that selected it, `verify: select:` for
# one this check would test and `verify: ci:` for one it leaves to CI, and exits
# 0, or 2 when the selection could not be read. scripts/verify_readers_test.go
# asks it.
#
# Exit status: 0 when every check that ran passed, 1 when one failed, 2 when the
# change could not be read. A required tool that is missing is a failure. Every
# step runs even after an earlier one failed, so one run reports everything.

set -uo pipefail

# ONE CHECKOUT AND ONE MODULE GRAPH for what is selected and what is checked: a
# CDPATH could take a bare cd into another checkout, and a go.work above this one
# could resolve the module differently from CI.
unset CDPATH
export GOWORK=off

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
	for path in "$@"; do
		normal=$path
		while case "$normal" in ./*) true ;; *) false ;; esac do
			normal=${normal#./}
		done
		case "$normal" in
		"" | . | .. | /* | ../* | */.. | */../* | */. | */./* | *//* | */)
			cannot_tell "--select-for takes paths inside the checkout, relative to its root and without . or .. components: $path"
			;;
		esac
		select_paths+=("$normal")
	done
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
	if ! : >"$list"; then
		cannot_tell "could not record the paths asked about"
	fi
	for path in "${select_paths[@]}"; do
		if ! printf '%s\0' "$path" >>"$list"; then
			cannot_tell "could not record the path $path"
		fi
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
# --select-for keeps the pair, which is reported once the selection is final.
sel_path=()
sel_dir=()
sel_why=()
sel_ci=()
add_pkg() {
	local dir=$1 why=$2 path=$3
	if [ "$select_only" -eq 1 ]; then
		sel_path+=("$path")
		sel_dir+=("$dir")
		sel_why+=("$why")
		sel_ci+=(0)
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

	# ONE PATH A LINE, A TAB BETWEEN FIELDS, below: a path that holds either cannot
	# be carried, and is could-not-tell rather than a path nothing reads.
	case "$path" in
	*$'\t'* | *$'\n'*)
		cannot_tell "a changed path holds a tab or a newline, which the selection cannot carry: $(printf '%q' "$path")"
		;;
	esac

	# An instruction file is embedded or read like any other; only the nearest
	# package's selection, below, passes it by.
	case "$path" in
	*.go) ;;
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
# literal path a Go file in the module reads outside its own package. A checkout
# without the file cannot say what reads its files, which is could-not-tell.
readers_map=scripts/verify-readers.tsv
if [ "${#embed_paths[@]}" -gt 0 ]; then
	if [ ! -f "$readers_map" ]; then
		say "$readers_map is missing, so what reads a changed file by a path is not known"
		fail "$readers_map (missing)"
	elif ! for path in "${embed_paths[@]}"; do
		# A SESSION'S INSTRUCTIONS ARE NO PACKAGE'S READ: a directory a structural
		# test walks for its Go source holds them, and is read for nothing else.
		case "$path" in
		CLAUDE.md | */CLAUDE.md | AGENTS.md | */AGENTS.md) ;;
		*) printf '%s\n' "$path" || cannot_tell "could not write the changed paths for $readers_map" ;;
		esac
	done >"$work/read-paths"; then
		cannot_tell "could not write the changed paths for $readers_map"
	elif ! awk -F '\t' '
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
	else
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
fi

# WHAT EMBEDS A CHANGED FILE, AND WHAT IMPORTS THAT, read from the go tool with
# its tests (-test: a test's embeds are listed only then) for this host and every
# platform billet builds, since a file behind a build tag embeds and imports too.
# A deleted file is embedded by every package whose embed patterns match it or a
# directory above it, as `//go:embed assets` did. A listing that fails, or names
# an error on any record (a test variant's included) other than a platform's or a
# test-only directory's having no files, is could-not-tell, never "nothing embeds
# it"; and the importers' own importers are CI's. A package that does not build
# on this host, however it was selected, is named for CI rather than checked.
embed_modules=()
not_here=()
for path in ${embed_paths[@]+"${embed_paths[@]}"}; do
	if m=$(module_of "$(dirname "$path")"); then
		contains "$m" ${embed_modules[@]+"${embed_modules[@]}"} || embed_modules+=("$m")
	fi
done
if [ "${#embed_modules[@]}" -gt 0 ]; then
	if ! host_platform=$(GOWORK=off go env GOHOSTOS GOHOSTARCH) || [ -z "$host_platform" ]; then
		cannot_tell "go env could not name this host's platform"
	fi
	host_platform=${host_platform%%$'\n'*}/${host_platform#*$'\n'}
	platforms=("$host_platform")
	for platform in darwin/arm64 linux/amd64 linux/arm64; do
		contains "$platform" "${platforms[@]}" || platforms+=("$platform")
	done
	: >"$work/embed-paths"
	for path in "${embed_paths[@]}"; do
		exists=0
		[ -e "$path" ] || [ -L "$path" ] && exists=1
		if ! printf '%s\t%s\n' "$path" "$exists" >>"$work/embed-paths"; then
			cannot_tell "could not write the changed paths for the go tool's listing"
		fi
	done
fi
# Each package once a platform: its import path, every import its tests included,
# its embeds and its tests', its embed patterns and its tests', each separated by
# US (\037, which no path billet keeps holds), and its error, quoted so it stays
# on its line; a dependency's error is marked so, since no exemption below is one.
listing='{{.ImportPath}}{{"\t"}}{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}{{"\t"}}{{range .EmbedFiles}}{{.}}{{"\037"}}{{end}}{{range .TestEmbedFiles}}{{.}}{{"\037"}}{{end}}{{range .XTestEmbedFiles}}{{.}}{{"\037"}}{{end}}{{"\t"}}{{range .EmbedPatterns}}{{.}}{{"\037"}}{{end}}{{range .TestEmbedPatterns}}{{.}}{{"\037"}}{{end}}{{range .XTestEmbedPatterns}}{{.}}{{"\037"}}{{end}}{{"\t"}}{{with .Error}}{{printf "%q" .Err}}{{else}}{{range .DepsErrors}}dependency {{printf "%q" .Err}}{{end}}{{end}}'
for m in ${embed_modules[@]+"${embed_modules[@]}"}; do
	label=$m
	[ "$m" = . ] && label="the root module"
	if ! modpath=$(CDPATH='' cd -- "$m" && GOWORK=off go list -m -f '{{.Path}}') || [ -z "$modpath" ] ||
		case "$modpath" in *$'\n'*) true ;; *) false ;; esac then
		say "$label: go list -m could not name the module, so what embeds its changed files is not known"
		fail "$label: what embeds the changed files"
		continue
	fi
	: >"$work/listing"
	listed=1
	for platform in "${platforms[@]}"; do
		where=other
		[ "$platform" = "$host_platform" ] && where=host
		if ! (CDPATH='' cd -- "$m" && GOWORK=off GOOS=${platform%/*} GOARCH=${platform#*/} \
			go list -e -test -f "$where"$'\t'"$listing" ./... >>"$work/listing"); then
			listed=0
		fi
	done
	if [ "$listed" -eq 0 ]; then
		say "$label: go list could not list the packages, so what embeds its changed files is not known"
		fail "$label: what embeds the changed files"
		continue
	fi
	if ! awk -F '\t' -v mod="$modpath" -v mdir="$m" -v max="${VERIFY_MAX_IMPORTERS:-10}" '
		function dirof(ip, rest) {
			if (ip == mod) return mdir
			rest = substr(ip, length(mod) + 2)
			return mdir == "." ? rest : mdir "/" rest
		}
		function parent(path, i) {
			for (i = length(path); i > 0; i--) if (substr(path, i, 1) == "/") return substr(path, 1, i - 1)
			return "."
		}
		# globre is an embed pattern (path.Match) as an anchored regular expression.
		function globre(p, i, c, out, inclass) {
			out = "^"
			for (i = 1; i <= length(p); i++) {
				c = substr(p, i, 1)
				if (c == "\\" && i < length(p)) {
					i++
					c = substr(p, i, 1)
					out = out (index("\\.+()|{}^$*?[]", c) > 0 ? "\\" c : c)
				} else if (inclass) {
					out = out c
					if (c == "]") inclass = 0
				} else if (c == "*") {
					out = out "[^/]*"
				} else if (c == "?") {
					out = out "[^/]"
				} else if (c == "[") {
					# A CLASS NEVER MATCHES A SEPARATOR in path.Match.
					inclass = 1
					if (substr(p, i + 1, 1) == "^") { out = out "[^/"; i++ } else out = out "["
				} else if (index("\\.+()|{}^$", c) > 0) {
					out = out "\\" c
				} else {
					out = out c
				}
			}
			return out "$"
		}
		function embedded(full, ip) {
			if ((full, ip) in embeds) return
			embeds[full, ip] = 1
			list[full] = list[full] " " ip
		}
		NR == FNR { want[$1] = 1; exists[$1] = $2; next }
		# THE ERROR OF EVERY RECORD FIRST, a test variant included: an unmatched test
		# embed is reported on "p [p.test]", a broken test on "p.test". A platform
		# with no files for a package, or a directory of tests alone, is no error.
		$6 != "" && $6 !~ /^"build constraints exclude all Go files in / && $6 !~ /^"no non-test Go files in / {
			print "ERR\t" $2 "\t" $6
			next
		}
		# A test variant (p [p.test]) and a test main (p.test) are the go tool'"'"'s,
		# and their package is listed whole as itself.
		$2 ~ /[ \[]/ || $2 ~ /\.test$/ { next }
		index($2, mod) != 1 || (length($2) > length(mod) && substr($2, length(mod) + 1, 1) != "/") { next }
		{
			ip = $2
			dir[ip] = dirof(ip)
			if ($1 == "host") {
				onhost[ip] = 1
				if ($6 == "") here[ip] = 1
			}
			imports[ip] = imports[ip] " " $3 " "
			ne = split($4, e, "\037")
			for (i = 1; i <= ne; i++) {
				if (e[i] == "") continue
				full = dir[ip] == "." ? e[i] : dir[ip] "/" e[i]
				if (full in want) embedded(full, ip)
			}
			np = split($5, pats, "\037")
			for (i = 1; i <= np; i++) {
				pat = pats[i]
				sub(/^all:/, "", pat)
				if (pat != "") patterns[ip] = patterns[ip] "\037" globre(pat)
			}
		}
		END {
			# A PACKAGE ANOTHER PLATFORM LISTS AND THIS HOST DOES NOT does not build
			# here: ./... leaves out a package whose every file a build tag excludes.
			for (ip in dir) if (!(ip in onhost)) print "NOTHERE\t" dir[ip]
			# A DELETED FILE IS EMBEDDED BY THE PACKAGE WHOSE PATTERN MATCHES IT, or a
			# directory above it that the pattern embedded whole.
			for (full in want) {
				if (exists[full] == 1) continue
				for (ip in patterns) {
					prefix = dir[ip] == "." ? "" : dir[ip] "/"
					if (prefix != "" && index(full, prefix) != 1) continue
					rel = substr(full, length(prefix) + 1)
					np = split(patterns[ip], res, "\037")
					matched = 0
					for (q = rel; q != "." && q != "" && !matched; q = parent(q)) {
						for (i = 1; i <= np; i++) if (res[i] != "" && q ~ res[i]) { matched = 1; break }
					}
					if (matched) embedded(full, ip)
				}
			}
			# PAST max IMPORTERS, THE IMPORTERS ARE LEFT TO CI: a migration is embedded by
			# internal/state, which 26 packages import (the e2e suite and the
			# composition root among them), and testing them all would make the
			# narrow check a full one. scripts, which #1161 is about, has one,
			# internal/provider/ec2.
			for (full in list) {
				ne = split(list[full], by, " ")
				for (i = 1; i <= ne; i++) {
					rule = exists[full] == 1 ? "embeds it" : "embedded it"
					print (by[i] in here ? "SEL" : "CI") "\t" full "\t" dir[by[i]] "\t" rule
					n = 0
					for (p in dir) if (p != by[i] && index(imports[p], " " by[i] " ") > 0) n++
					over = n > max ? ", one of " n " past the " max " tested here" : ""
					for (p in dir) {
						if (p != by[i] && index(imports[p], " " by[i] " ") > 0) {
							print (p in here && over == "" ? "SEL" : "CI") "\t" full "\t" dir[p] "\timports " dir[by[i]] ", which " rule over
						}
					}
				}
			}
		}' "$work/embed-paths" "$work/listing" >"$work/embedders.raw"; then
		cannot_tell "could not read what go list said embeds the changed files"
	fi
	if ! LC_ALL=C sort -u "$work/embedders.raw" >"$work/embedders"; then
		cannot_tell "could not sort what embeds the changed files"
	fi
	while IFS=$'\t' read -r verdict path pkg rule; do
		case "$verdict" in
		ERR)
			say "$label: go list names an error in $path, so what embeds its changed files is not known: $pkg"
			fail "$label: what embeds the changed files"
			;;
		NOTHERE) not_here+=("$path") ;;
		SEL) add_pkg "$pkg" "$path changed, and $pkg $rule" "$path" ;;
		*)
			say "$path changed, and $pkg $rule; CI tests it, not this check"
			if [ "$select_only" -eq 1 ]; then
				sel_path+=("$path")
				sel_dir+=("$pkg")
				sel_why+=("$path changed, and $pkg $rule")
				sel_ci+=(1)
			fi
			;;
		esac
	done <"$work/embedders"
done

# WHAT DOES NOT BUILD ON THIS HOST IS CI'S, however it was selected: a vet or a
# test of a package whose every file is for another platform fails here for
# nothing. Known only where a listing ran.
if [ "${#not_here[@]}" -gt 0 ] && [ "${#pkg_dirs[@]}" -gt 0 ]; then
	kept_dirs=()
	kept_why=()
	for i in "${!pkg_dirs[@]}"; do
		if contains "${pkg_dirs[$i]}" "${not_here[@]}"; then
			say "${pkg_dirs[$i]} does not build on this host ($host_platform); CI tests it, not this check"
		else
			kept_dirs+=("${pkg_dirs[$i]}")
			kept_why+=("${pkg_why[$i]}")
		fi
	done
	pkg_dirs=(${kept_dirs[@]+"${kept_dirs[@]}"})
	pkg_why=(${kept_why[@]+"${kept_why[@]}"})
fi

if [ "$select_only" -eq 1 ]; then
	# WHAT IS CHECKED, AND WHAT IS LEFT TO CI, after the host's filter: a package
	# the filter dropped is never reported as selected.
	for i in ${sel_dir[@]+"${!sel_dir[@]}"}; do
		if [ "${sel_ci[$i]}" -eq 0 ] && contains "${sel_dir[$i]}" ${pkg_dirs[@]+"${pkg_dirs[@]}"}; then
			printf 'verify: select: %s -> %s (%s)\n' "${sel_path[$i]}" "${sel_dir[$i]}" "${sel_why[$i]}"
		else
			printf 'verify: ci: %s -> %s (%s)\n' "${sel_path[$i]}" "${sel_dir[$i]}" "${sel_why[$i]}"
		fi
	done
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

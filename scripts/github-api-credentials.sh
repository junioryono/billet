#!/usr/bin/env bash
#
# github-api-credentials.sh TOKEN_FILE DIR SEEN_AS: write the curl configuration that
# answers GitHub's API with the token in TOKEN_FILE, and nothing else with it (#993).
#
# WHY. GitHub's runner-images template resolves dozens of releases through
# api.github.com with an anonymous curl, which GitHub allows 60 times an hour per
# address; a builder sharing its address with other jobs was refused at step 60 of
# the template (403, 2026-11-30, run 46353230041). The template's scripts are
# GitHub's and stay unedited, so the credential reaches them through curl's own
# configuration: CURL_HOME names DIR as seen by the curl that reads it (SEEN_AS),
# its .curlrc names a netrc there, and the netrc names api.github.com alone.
#
# A NETRC, NEVER A HEADER. A `header =` in a curlrc goes to every host the template
# downloads from; curl sends a netrc entry only to the machine it names, and not
# across a redirect to another (measured with curl 8.5.0 on ubuntu:24.04,
# 2026-11-30).
#
# THE TOKEN NEVER REACHES ARGV OR OUTPUT. It is read from a file, refused unquoted
# when it is not a token's characters, and written only into DIR's two files, each
# 0600. An installation token was 383 characters of letters, digits, `_`, `.` and
# `-` (2026-11-30), so that is the alphabet.
#
# Environment:
#   BILLET_GITHUB_API   the API's base URL: https://api.github.com (the default), or
#                       http://127.0.0.1:PORT for a test's stand-in. Nothing else is
#                       accepted, so no setting can name another recipient.
set -euo pipefail
# NO TRACE AND NO EXPORT: an inherited xtrace would print the token's expansion,
# and an inherited allexport would hand it to every command run after it is read.
set +x +a

fail() {
	echo "github-api-credentials: $*" >&2
	exit 1
}

[ "$#" -eq 3 ] || fail "usage: github-api-credentials.sh TOKEN_FILE DIR SEEN_AS"
token_file=$1 dir=$2 seen_as=$3

api=${BILLET_GITHUB_API:-https://api.github.com}
case "$api" in
https://api.github.com) host=api.github.com ;;
http://127.0.0.1:*)
	host=127.0.0.1
	port=${api#http://127.0.0.1:}
	case "$port" in
	'' | *[!0-9]*) fail "BILLET_GITHUB_API is neither GitHub's API nor a local stand-in" ;;
	esac
	;;
*) fail "BILLET_GITHUB_API is neither GitHub's API nor a local stand-in" ;;
esac
case "$seen_as" in
/*) ;;
*) fail "SEEN_AS must be an absolute path" ;;
esac
case "$seen_as" in
*[!A-Za-z0-9/._-]*) fail "SEEN_AS holds a character a curlrc would have to quote" ;;
esac

[ -r "$token_file" ] || fail "cannot read the token file"
# A REGULAR FILE OF A TOKEN'S SIZE, before it is read whole: a FIFO would hold the
# writer, and a device would never end.
size=0
if [ ! -f "$token_file" ] || ! size=$(wc -c <"$token_file") || [ "$size" -gt 4097 ]; then
	fail "the token file is not a regular file of a token's size"
fi
# A NUMBER, as BSD wc pads it with spaces.
size=$((size + 0))
# NEVER EXPORTED, whatever the caller exported under the same name.
declare +x token
# THE FILE'S OWN BYTES, before the shell reads them: a command substitution drops a
# NUL and every trailing newline, so a file holding either would otherwise pass as
# the token without them. One line, of a token's characters, its newline optional.
bad=$(LC_ALL=C tr -d 'A-Za-z0-9_.-' <"$token_file" | od -An -tx1 | tr -d ' \n') ||
	fail "cannot read the token file"
case "$bad" in
'' | 0a) ;;
*) fail "the token holds a character a GitHub token does not, or is more than one line (${size} bytes read)" ;;
esac
# NO MORE THAN A TOKEN'S SIZE, whatever the file became since it was measured.
token=$(head -c 4098 -- "$token_file") || fail "cannot read the token file"
# NEVER QUOTED: what is wrong with it is said by its length and its alphabet alone.
case "$token" in
'') fail "the token file is empty" ;;
*[!A-Za-z0-9_.-]*) fail "the token holds a character a GitHub token does not (${#token} characters read)" ;;
esac
[ "${#token}" -le 4096 ] || fail "the token is ${#token} characters, longer than any GitHub token"

[ -d "$dir" ] || fail "$dir is not a directory"
umask 077
rm -f -- "$dir/netrc" "$dir/.curlrc"
# printf IS A BUILTIN, so the token is in no process's argv.
printf 'machine %s login x-access-token password %s\n' "$host" "$token" >"$dir/netrc"
printf 'netrc-file = "%s/netrc"\n' "$seen_as" >"$dir/.curlrc"
chmod 0600 "$dir/netrc" "$dir/.curlrc"

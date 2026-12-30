#!/bin/sh
# secret-scan.sh: scans the commits of a pull request or of a push for secrets with gitleaks, a pinned release checked by its sha256.
# Usage: sh secret-scan.sh [<base> <head>]
#   Without arguments, on a push (GITHUB_EVENT_NAME=push) to the default branch or a tag, the head is GITHUB_SHA. On a
#   branch the base is the event's "before", else (all zeros, missing or not in the checkout) the newest v* tag before
#   the head; on a tag it is that tag first, else "before". Only v* tags count: their own push is scanned. With neither,
#   the whole history of the head is scanned.
#   Else the range comes from the pull request event (GITHUB_EVENT_PATH: the base and head sha), else
#   from GITHUB_BASE_REF (origin/<base ref>..HEAD). The checkout needs the whole history (fetch-depth 0) and the tags;
#   a push in a shallow checkout is refused.
#   It downloads gitleaks 8.30.1 for linux x64 (or macOS arm64, for a local run) from the project's GitHub release with
#   curl, refuses it unless its sha256 equals the pinned one, unpacks it into a temporary folder and runs
#   "gitleaks git" on that range with --redact and --no-color. A merge commit is diffed against its first parent, so
#   text added while resolving a merge is read too. An error in gitleaks' log fails the run even when gitleaks exits 0. It sends nothing out and needs no key.
#   For each finding it prints only the rule, the file and the line, never the secret or the matched text.
#   KIT_CURL names another curl, KIT_GITLEAKS an already checked gitleaks binary to use instead of the download (the
#   tests). A product copies this file: docs/adopt.md, "Secret scan in CI". It stands alone (no lib.sh).
# Needs: curl, tar, jq, git, and sha256sum or shasum. Exit: 0 no finding, 1 a finding, 2 usage error,
#   3 the download or the scan failed (a wrong checksum among them).
set -eu
usage() { echo "usage: sh secret-scan.sh [<base> <head>]" >&2; exit 2; }
# An upgrade must check that a git failure (try a range that does not resolve) is still logged as ERR or FTL: gitleaks
# exits 0 on it, so that log line is all that fails the run.
version=8.30.1
# The project's release address, in two parts so no line names an owner and a repository as one address.
gh=https://github.com; project=gitleaks/gitleaks
ref_re='^[A-Za-z0-9][A-Za-z0-9._/-]*$'
is_ref() { printf '%s' "$1" | awk -v re="$ref_re" '{ n++; if ($0 !~ re || $0 ~ /\.\./) bad = 1 } END { exit !(n == 1 && !bad) }'; }
is_sha() { case $1 in *[!0-9a-f]*) return 1 ;; esac; [ "${#1}" = 40 ] || [ "${#1}" = 64 ]; }
no_range() { echo "secret-scan: no range: give <base> <head>, or run on a pull request, or on a push to the default branch or a tag" >&2; usage; }
in_checkout() { git rev-parse --quiet --verify "$1^{commit}" >/dev/null 2>&1; }
# push_range: sets head and base; an empty base means the whole history of head.
push_range() {
  head=${GITHUB_SHA:-}
  is_sha "$head" || { echo "secret-scan: GITHUB_SHA is not a commit sha" >&2; usage; }
  [ -f "${GITHUB_EVENT_PATH:-}" ] || no_range
  case ${GITHUB_REF:-} in
    refs/tags/*) ;;
    *) branch=$(jq -er '.repository.default_branch' "$GITHUB_EVENT_PATH" 2>/dev/null) || no_range
      [ "${GITHUB_REF:-}" = "refs/heads/$branch" ] || no_range ;;
  esac
  shallow=$(git rev-parse --is-shallow-repository) || exit 3
  [ "$shallow" = false ] || { echo "secret-scan: a shallow checkout: use fetch-depth 0" >&2; exit 3; }
  in_checkout "$head" || { echo "secret-scan: the pushed commit is not in the checkout" >&2; exit 3; }
  before=$(jq -r '.before // ""' "$GITHUB_EVENT_PATH") || exit 3
  if [ -n "$before" ]; then
    is_sha "$before" || { echo "secret-scan: the event's before is not a commit sha" >&2; usage; }
    # All zeros (a new ref) and a commit a forced push left behind are not there.
    in_checkout "$before" || before=
  fi
  tag=$(git describe --tags --abbrev=0 --match 'v*' "$head^" 2>/dev/null) || tag=
  # An empty base: neither is there, so everything is scanned.
  case $GITHUB_REF in
    refs/tags/*) base=${tag:-$before} ;;
    *) base=${before:-$tag} ;;
  esac
}


case $# in
  2) base=$1; head=$2 ;;
  0)
    if [ "${GITHUB_EVENT_NAME:-}" = push ]; then push_range
    elif [ -n "${GITHUB_EVENT_PATH:-}" ] && [ -f "$GITHUB_EVENT_PATH" ] &&
      base=$(jq -er '.pull_request.base.sha' "$GITHUB_EVENT_PATH" 2>/dev/null) &&
      head=$(jq -er '.pull_request.head.sha' "$GITHUB_EVENT_PATH" 2>/dev/null); then :
    elif [ -n "${GITHUB_BASE_REF:-}" ]; then base=origin/$GITHUB_BASE_REF; head=HEAD
    else no_range; fi ;;
  *) usage ;;
esac
# Only a push may leave the base empty.
if [ -z "$base" ] && [ "$#" = 0 ] && [ "${GITHUB_EVENT_NAME:-}" = push ]; then range=$head
elif is_ref "$base"; then range=$base..$head
else range=; fi
if [ -z "$range" ] || ! is_ref "$head"; then echo "secret-scan: a base or head that is not a plain git name" >&2; usage; fi

T=$(mktemp -d "${TMPDIR:-/tmp}/secret-scan.XXXXXX") || exit 3
trap 'rm -rf "${T:?}"' EXIT; trap 'exit 130' INT TERM

if [ -n "${KIT_GITLEAKS:-}" ]; then
  bin=$KIT_GITLEAKS
else
  case $(uname -s)/$(uname -m) in
    Linux/x86_64) asset=linux_x64; want=551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb ;;
    Darwin/arm64) asset=darwin_arm64; want=b40ab0ae55c505963e365f271a8d3846efbc170aa17f2607f13df610a9aeb6a5 ;;
    *) echo "secret-scan: no pinned gitleaks for $(uname -s) $(uname -m)" >&2; exit 3 ;;
  esac
  file=gitleaks_${version}_$asset.tar.gz
  url=$gh/$project/releases/download/v$version/$file
  "${KIT_CURL:-curl}" -q --fail --silent --show-error --location --proto =https --max-time 120 -o "$T/$file" "$url" ||
    { echo "secret-scan: the download of $file failed" >&2; exit 3; }
  if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum "$T/$file"); else got=$(shasum -a 256 "$T/$file"); fi
  got=${got%% *}
  [ "$got" = "$want" ] || { echo "secret-scan: refused: $file has sha256 $got, the pinned one is $want" >&2; exit 3; }
  { mkdir "$T/bin" && tar -xzf "$T/$file" -C "$T/bin" gitleaks; } || { echo "secret-scan: $file did not unpack" >&2; exit 3; }
  bin=$T/bin/gitleaks
fi

echo "secret-scan: gitleaks $version on $range"
rc=0
# git log shows no diff for a merge commit unless told to; gitleaks splits these options on spaces.
"$bin" git --log-opts="--diff-merges=first-parent $range" --redact --no-banner --no-color --exit-code 1 \
  --report-format json --report-path "$T/report.json" >"$T/log" 2>&1 || rc=$?
n=$(jq -er 'length' "$T/report.json" 2>/dev/null) || n=
# gitleaks exits 0 with an empty report when git itself fails, such as on a range that does not resolve.
errors=
if grep -q -E '^[0-9:APMapm ]*(ERR|FTL)' "$T/log"; then errors=1; fi
if [ -z "$n" ] || { [ "$n" = 0 ] && [ -n "$errors" ]; }; then
  echo "secret-scan: gitleaks gave no report or logged an error (exit $rc); its log, without the lines that could hold a secret:" >&2
  grep -E '^[0-9:APMapm ]*(ERR|WRN|FTL|INF)' "$T/log" | grep -v -i 'secret\|match' >&2 || true
  exit 3
fi
if [ "$n" = 0 ] && [ "$rc" = 0 ]; then echo "secret-scan: no finding"; exit 0; fi
if [ "$n" = 0 ]; then echo "secret-scan: gitleaks failed (exit $rc) with no finding" >&2; exit 3; fi
echo "secret-scan: $n finding(s); the secrets are not printed:" >&2
jq -r '.[] | "  \(.RuleID)  \(.File):\(.StartLine)  commit \(.Commit[0:12])"' "$T/report.json" >&2
echo "secret-scan: remove each secret from the branch history and rotate it; a false find gets a gitleaks:allow comment" >&2
exit 1

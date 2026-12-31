#!/bin/sh
# secret-scan.sh: scans the commits of a pull request or of a push for secrets with gitleaks, a pinned release checked by its sha256.
# Usage: sh secret-scan.sh [<base> <head>]
#        sh secret-scan.sh --get <folder>   (only puts the pinned, checked gitleaks into that folder)
#   Without arguments, on a push (GITHUB_EVENT_NAME=push) to the default branch or a tag, the head is GITHUB_SHA. On a
#   branch the base is the newest v* tag at or behind the event's "before", else "before" itself, else (all zeros,
#   missing or not in the checkout) the newest v* tag before the head; on a tag it is that last tag first, else
#   "before". Only v* tags count: their own push is scanned. With neither, the whole history of the head is scanned.
#   Else the range comes from the pull request event (GITHUB_EVENT_PATH: the base and head sha), else
#   from GITHUB_BASE_REF (origin/<base ref>..HEAD). The checkout needs the whole history (fetch-depth 0) and the tags;
#   a push in a shallow checkout is refused.
#   It downloads gitleaks 8.30.1 for linux x64 (or macOS arm64, for a local run) from the project's GitHub release with
#   curl, refuses it unless its sha256 equals the pinned one, unpacks it into a temporary folder and runs
#   "gitleaks git" on that range with --redact and --no-color. A merge commit is diffed against its first parent, so
#   text added while resolving a merge is read too, and --text reads files that git treats as binary. An error in gitleaks' log fails the run even when gitleaks exits 0. It sends nothing out and needs no key.
#   For each finding it prints only the rule, the file and the line, never the secret or the matched text.
#   The config is .gitleaks.toml in the current folder, else gitleaks' default rules; no other config file and neither
#   GITLEAKS_CONFIG nor GITLEAKS_CONFIG_TOML is read. A .gitleaks.toml is checked first: gitleaks runs with it on a few
#   made-up samples in a temporary repository, one per rule of $sample_rules, and a sample that no rule finds stops the
#   run. It cannot see an allowlist for a path, a file type (such as \.txt$) or a value, nor a rule that has no sample: a
#   person reads those in the pull request, so a range that changes .gitleaks.toml, .gitleaksignore or the file that
#   path = "..." under [extend] names gets a line that says so. A file reached another way (a second extend, a symbolic
#   link, extend written as an inline table) gets no line.
#   KIT_CURL names another curl, KIT_GITLEAKS an already checked gitleaks binary to use instead of the download (the
#   tests). A product copies this file: docs/adopt.md, "Secret scan in CI". It stands alone (no lib.sh).
# Needs: curl, tar, jq, git, and sha256sum or shasum. Exit: 0 no finding, 1 a finding, 2 usage error,
#   3 the download or the scan failed (a wrong checksum among them), or .gitleaks.toml leaves a sample unfound.
set -eu
unset GITLEAKS_CONFIG GITLEAKS_CONFIG_TOML
usage() { echo "usage: sh secret-scan.sh [<base> <head>] | --get <folder>" >&2; exit 2; }
# An upgrade must check that a git failure (try a range that does not resolve) is still logged as ERR or FTL: gitleaks
# exits 0 on it, so that log line is all that fails the run. It must also check that each sample is still found by the
# default rules (the tests do, with a real gitleaks).
version=8.30.1
sample_rules='github-pat aws-access-token private-key'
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
  # By its full name: a branch of the same name makes the short one ambiguous.
  tag=${tag:+refs/tags/$tag}
  # An empty base: neither is there, so everything is scanned.
  case $GITHUB_REF in
    refs/tags/*) base=${tag:-$before} ;;
    *) base=${before:-$tag}
      # The run of the push that ended at before may have been dropped: a concurrency group keeps only the newest
      # waiting run. So start at the newest v* tag at or behind before. That tag is an ancestor of before, so all it
      # reaches before reaches too, and tag..head holds every commit of before..head: never a shorter range. A tag
      # above before (a fast-forward over it) is not taken, as its own push may have had no scan.
      if [ -n "$before" ] && old=$(git describe --tags --abbrev=0 --match 'v*' "$before" 2>/dev/null) &&
        is_ref "$old" && git merge-base --is-ancestor "refs/tags/$old" "$before" 2>/dev/null; then base=refs/tags/$old; fi ;;
  esac
}

get=
case $# in
  2) if [ "$1" = --get ]; then get=$2; base=HEAD; head=HEAD; [ -n "$get" ] || usage; else base=$1; head=$2; fi ;;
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

if [ -n "${KIT_GITLEAKS:-}" ] && [ -z "$get" ]; then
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

if [ -n "$get" ]; then
  { mkdir -p -- "$get" && cp "$bin" "$get/gitleaks"; } || { echo "secret-scan: could not write into the folder" >&2; exit 3; }
  echo "secret-scan: gitleaks $version is in the folder"; exit 0
fi

# plain: text safe to print in a CI log: no colour code, no control character but the newline, and no "##[", which
# GitHub reads as a workflow command anywhere in a line. gitleaks colours a config error also with --no-color.
esc=$(printf '\033')
plain() { LC_ALL=C sed -e "s/$esc\[[0-9;]*m//g" -e 's/##\[/# #[/g' | LC_ALL=C tr -d '\000-\011\013-\037\177'; }
# The lines of gitleaks' log $1, without the lines that could hold a secret.
show_log() { plain <"$1" | grep -E '^[0-9:APMapm ]*(ERR|WRN|FTL|INF)' | grep -v -i 'secret\|match' >&2 || true; }
# sample <rule>: made-up text that the default rule finds, put together here so that no scan flags this file.
sample() {
  body=x7Kq2Vn9Rt4Lw8Zc3Hs6Jd1Fg5Mb0Py7Uk4T
  case $1 in
    github-pat) printf '%s_%s\n' ghp "$body" ;;
    aws-access-token) printf '%s%s\n' AKI AQ3ZT7XKW5NRB2VHM ;;
    private-key) printf -- '-----%s %s-----\n' BEGIN 'PRIVATE KEY' "$body$body" '' END 'PRIVATE KEY' ;;
  esac
}
# check_config: stops unless gitleaks finds every sample with the repository's own .gitleaks.toml. It runs in the
# current folder, so a relative "path" under [extend] resolves as in the real scan.
check_config() {
  # Names that no common allowlist holds: kx/n1, kx/n2 and so on.
  mkdir -p "$T/samples/kx" || exit 3
  i=0
  for rule in $sample_rules; do i=$((i + 1)); sample "$rule" >"$T/samples/kx/n$i" || exit 3; done
  # In a hook, git's own variables name the caller's repository and its object folders.
  # shellcheck disable=SC2046  # a list of plain names
  (unset $(git rev-parse --local-env-vars)
    git init -q --template= "$T/samples" && git -C "$T/samples" add -f . &&
      git -C "$T/samples" -c user.name=kit -c user.email=kit -c commit.gpgSign=false -c core.hooksPath=/dev/null \
        commit -q -m samples &&
      "$bin" git --config .gitleaks.toml --redact --no-banner --no-color --exit-code 0 \
        --report-format json --report-path "$T/samples.json" "$T/samples") >"$T/samples.log" 2>&1 ||
    { echo "secret-scan: the check of .gitleaks.toml failed; the log:" >&2; show_log "$T/samples.log"; exit 3; }
  # Any rule may find a sample, so a repository can put a wider rule of its own in the place of a default one.
  missing=; i=0
  for rule in $sample_rules; do
    i=$((i + 1))
    jq -e --arg f "kx/n$i" 'any(.[]; .File == $f)' "$T/samples.json" >/dev/null 2>&1 || missing="$missing $rule"
  done
  [ -n "$missing" ] || return 0
  echo "secret-scan: .gitleaks.toml switches rules off; a sample was not found for:$missing" >&2
  echo "secret-scan: start the file with [extend] and useDefault = true, without these in disabledRules (or with a rule of your own that finds them), then add a narrow allowlist" >&2
  exit 3
}

echo "secret-scan: gitleaks $version on $range"
# One config for both runs, always named, so gitleaks looks for none by itself (it would take a .gitleaks.json first).
config=.gitleaks.toml; extended=
if [ -f "$config" ]; then
  extended=$(awk '/^[ \t]*\[/ { on = ($0 ~ /^[ \t]*\[[ \t]*extend[ \t]*\]/) }
    on && /^[ \t]*path[ \t]*=/ { sub(/^[^=]*=[ \t]*/, ""); q = substr($0, 1, 1); if (q != "\"" && q != "\047") exit
      s = substr($0, 2); sub(q ".*", "", s); print s; exit }' "$config") || exit 3
else config=$T/default.toml; printf '[extend]\nuseDefault = true\n' >"$config" || exit 3; fi
changed=$(for f in .gitleaks.toml .gitleaksignore "$extended"; do
  [ -z "$f" ] || git --literal-pathspecs log --format= --name-only --diff-merges=first-parent "$range" -- "$f" 2>/dev/null || :
done | sort -u | plain | tr '\n' ' ')
[ -z "$changed" ] || echo "secret-scan: for the reader: this range changes what the scan skips: ${changed% }"
if [ "$config" = .gitleaks.toml ]; then check_config; fi
rc=0
# git log shows no diff for a merge commit unless told to, nor for a file it treats as binary (a .gitattributes line can
# say so of any file) without --text; gitleaks splits these options on spaces.
"$bin" git --config "$config" --log-opts="--text --diff-merges=first-parent $range" --redact --no-banner --no-color --exit-code 1 \
  --report-format json --report-path "$T/report.json" >"$T/log" 2>&1 || rc=$?
n=$(jq -er 'length' "$T/report.json" 2>/dev/null) || n=
# gitleaks exits 0 with an empty report when git itself fails, such as on a range that does not resolve.
errors=
if plain <"$T/log" | grep -E '^[0-9:APMapm ]*(ERR|FTL)' >/dev/null; then errors=1; fi
if [ -z "$n" ] || { [ "$n" = 0 ] && [ -n "$errors" ]; }; then
  echo "secret-scan: gitleaks gave no report or logged an error (exit $rc); its log, without the lines that could hold a secret:" >&2
  show_log "$T/log"
  exit 3
fi
if [ "$n" = 0 ] && [ "$rc" = 0 ]; then echo "secret-scan: no finding"; exit 0; fi
if [ "$n" = 0 ]; then echo "secret-scan: gitleaks failed (exit $rc) with no finding" >&2; exit 3; fi
echo "secret-scan: $n finding(s); the secrets are not printed:" >&2
# The branch chooses these names. A line that starts with "::", spaces before it or not, is a workflow command, so each
# line starts with "- " and a control character in a name becomes "?".
jq -r 'def p: tostring | gsub("[[:cntrl:]]"; "?");
  .[] | "  - \(.RuleID | p)  \(.File | p):\(.StartLine)  commit \(.Commit[0:12] | p)"' "$T/report.json" | plain >&2
echo "secret-scan: rotate each secret; removing it in a later commit does not clear the finding, as each commit is read; a false find: docs/adopt.md, \"Secret scan in CI\"" >&2
exit 1

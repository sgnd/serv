#!/bin/sh
# secret-scan.sh: scans the commits of a pull request for secrets with gitleaks, a pinned release checked by its sha256.
# Usage: sh secret-scan.sh [<base> <head>]
#   Without arguments the range comes from the pull request event (GITHUB_EVENT_PATH: the base and head sha), else
#   from GITHUB_BASE_REF (origin/<base ref>..HEAD). The checkout needs the whole history (fetch-depth 0).
#   It downloads gitleaks 8.30.1 for linux x64 (or macOS arm64, for a local run) from the project's GitHub release with
#   curl, refuses it unless its sha256 equals the pinned one, unpacks it into a temporary folder and runs
#   "gitleaks git" on <base>..<head> with --redact. It sends nothing out and needs no key.
#   For each finding it prints only the rule, the file and the line, never the secret or the matched text.
#   KIT_CURL names another curl, KIT_GITLEAKS an already checked gitleaks binary to use instead of the download (the
#   tests). A product copies this file: docs/adopt.md, "Secret scan in CI". It stands alone (no lib.sh).
# Needs: curl, tar, jq, git, and sha256sum or shasum. Exit: 0 no finding, 1 a finding, 2 usage error,
#   3 the download or the scan failed (a wrong checksum among them).
set -eu
usage() { echo "usage: sh secret-scan.sh [<base> <head>]" >&2; exit 2; }
version=8.30.1
# The project's release address, in two parts so no line names an owner and a repository as one address.
gh=https://github.com; project=gitleaks/gitleaks
ref_re='^[A-Za-z0-9][A-Za-z0-9._/-]*$'
is_ref() { printf '%s' "$1" | awk -v re="$ref_re" '{ n++; if ($0 !~ re || $0 ~ /\.\./) bad = 1 } END { exit !(n == 1 && !bad) }'; }

case $# in
  2) base=$1; head=$2 ;;
  0)
    if [ -n "${GITHUB_EVENT_PATH:-}" ] && [ -f "$GITHUB_EVENT_PATH" ] &&
      base=$(jq -er '.pull_request.base.sha' "$GITHUB_EVENT_PATH" 2>/dev/null) &&
      head=$(jq -er '.pull_request.head.sha' "$GITHUB_EVENT_PATH" 2>/dev/null); then :
    elif [ -n "${GITHUB_BASE_REF:-}" ]; then base=origin/$GITHUB_BASE_REF; head=HEAD
    else echo "secret-scan: no range: give <base> <head>, or run on a pull request" >&2; usage; fi ;;
  *) usage ;;
esac
if ! is_ref "$base" || ! is_ref "$head"; then echo "secret-scan: a base or head that is not a plain git name" >&2; usage; fi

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

echo "secret-scan: gitleaks $version on $base..$head"
rc=0
"$bin" git --log-opts="$base..$head" --redact --no-banner --exit-code 1 \
  --report-format json --report-path "$T/report.json" >"$T/log" 2>&1 || rc=$?
n=$(jq -er 'length' "$T/report.json" 2>/dev/null) || n=
if [ -z "$n" ]; then
  echo "secret-scan: gitleaks gave no report (exit $rc); its log, without the lines that could hold a secret:" >&2
  grep -E '^[0-9:APMapm ]*(ERR|WRN|FTL|INF)' "$T/log" | grep -v -i 'secret\|match' >&2 || true
  exit 3
fi
if [ "$n" = 0 ] && [ "$rc" = 0 ]; then echo "secret-scan: no finding"; exit 0; fi
if [ "$n" = 0 ]; then echo "secret-scan: gitleaks failed (exit $rc) with no finding" >&2; exit 3; fi
echo "secret-scan: $n finding(s); the secrets are not printed:" >&2
jq -r '.[] | "  \(.RuleID)  \(.File):\(.StartLine)  commit \(.Commit[0:12])"' "$T/report.json" >&2
echo "secret-scan: remove each secret from the branch history and rotate it; a false find gets a gitleaks:allow comment" >&2
exit 1

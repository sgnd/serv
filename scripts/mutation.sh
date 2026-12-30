#!/usr/bin/env bash
# Mutation testing of the code that decides who may read or write what
# (.github/mutation-targets.txt), with mewt. It runs on a computer of a
# maintainer, not in CI: this repository is public, and the list of mutants
# that no test kills is a map of what the tests do not see.
#
#   scripts/mutation.sh             every target, one after the other
#   scripts/mutation.sh seal        one NAME of the targets
#
# Needs mewt (trailofbits/mewt 4.0.0; not installed by this script), Go, jq and
# timeout (gtimeout on macOS from coreutils). For the tests of private apps a
# local chain: anvil, and SERV_TEST_RPC=http://127.0.0.1:8545; without it those
# tests are skipped and the mutants only they would kill survive.
#
# The tests run in a copy of the repository with a Go build cache of its own,
# both in a new temporary folder that is removed at the end. The results go
# outside the repository, under MUTATION_OUT (default
# ${XDG_CACHE_HOME:-~/.cache}/serv-mutation), one folder per target and key.
# The key is the hash of the source file, of its test files, of the mewt
# version and of the settings: a target whose key has a finished result is not
# run again, and any change to one of them runs it again in full.
#
# Environment:
#   MUTATION_WRAP     the command put before each heavy step, a gate that waits
#                     until the computer has room (default
#                     ~/.claude/bin/when-runner-idle when it is there; set it
#                     empty to run without a gate)
#   MUTATION_LIMIT    minutes after which mewt is stopped (default 130); a
#                     stopped target proves nothing about the mutants it did
#                     not reach
#   MUTATION_TIMEOUT  seconds one mutant may take (default 300)
#   MUTATION_OUT      where the results go (see above)
#
# Exit: 0 every mutant was killed; 1 a mutant survived; 2 wrong input or a
# missing tool; 3 a target was stopped by MUTATION_LIMIT; 4 mewt failed.
set -Eeuo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
targets="$root/.github/mutation-targets.txt"
only=${1:-}
limit=${MUTATION_LIMIT:-130}
per_mutant=${MUTATION_TIMEOUT:-300}
out=${MUTATION_OUT:-${XDG_CACHE_HOME:-$HOME/.cache}/serv-mutation}
default_wrap="$HOME/.claude/bin/when-runner-idle"
if [ -n "${MUTATION_WRAP+set}" ]; then
  wrap=$MUTATION_WRAP
elif [ -x "$default_wrap" ]; then
  wrap=$default_wrap
else
  echo "mutation: no gate at $default_wrap: set MUTATION_WRAP to one, or set it empty to run without" >&2
  exit 2
fi

die() { echo "mutation: $*" >&2; exit 2; }
[[ "$limit" =~ ^[1-9][0-9]*$ ]] || die "MUTATION_LIMIT is a whole number of minutes, not $limit"
[[ "$per_mutant" =~ ^[1-9][0-9]*$ ]] || die "MUTATION_TIMEOUT is a whole number of seconds, not $per_mutant"
for tool in mewt go jq; do command -v "$tool" >/dev/null || die "$tool is not on PATH"; done
if command -v timeout >/dev/null; then stop_after=timeout
elif command -v gtimeout >/dev/null; then stop_after=gtimeout
else die "timeout is not on PATH (on macOS: gtimeout from coreutils)"; fi
case $out in "$root"|"$root"/*) die "MUTATION_OUT is inside the repository: $out" ;; esac
[ -n "${SERV_TEST_RPC:-}" ] || echo "mutation: SERV_TEST_RPC is not set: the tests on a chain are skipped, and the mutants only they kill survive" >&2

sha() { if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi | cut -d' ' -f1; }

scratch=$(mktemp -d "${TMPDIR:-/tmp}/serv-mutation.XXXXXX")
trap 'chmod -R u+w "$scratch" 2>/dev/null; rm -rf "$scratch"' EXIT
export GOCACHE="$scratch/gocache"
mewt_version=$(mewt --version)

status=0
found=
while IFS='|' read -r name source package tests; do
  case $name in '' | '#'*) continue ;; esac
  [ -z "$only" ] || [ "$name" = "$only" ] || continue
  found=1
  # shellcheck disable=SC2086 # the test files are a list
  names=$(cd "$root" && grep -h -o -E '^func (Test[A-Za-z0-9_]*)\(' $tests | sed -E 's/^func //; s/\($//' | sort -u | paste -sd'|' -)
  [ -n "$names" ] || die "$name: no Test functions in $tests"
  cmd="go test $package -run '^($names)\$' -count=1 -p 1 -vet=off -timeout 10m"
  settings="mutations ER IF IT NR; timeout $per_mutant; $cmd"
  # shellcheck disable=SC2086
  key=$( (cd "$root" && cat "$source" $tests; printf '%s\n%s\n' "$mewt_version" "$settings") | sha)
  dir="$out/$name/$key"
  if [ -f "$dir/done" ]; then
    echo "mutation: $name: kept result of the same key ($dir): $(cat "$dir/done")"
    [ ! -s "$dir/survivors.tsv" ] || status=1
    continue
  fi
  mkdir -p "$dir"

  copy="$scratch/$name"
  mkdir -p "$copy"
  (cd "$root" && git ls-files -z | xargs -0 tar -cf - | tar -xf - -C "$copy")
  # A red run without a mutation would kill every mutant.
  (cd "$copy" && $wrap sh -c "$cmd") >"$dir/baseline.log" 2>&1 || die "$name: its tests fail without a mutation ($dir/baseline.log)"
  {
    echo "db = \"$dir/mewt.sqlite\""
    echo '[log]'
    echo 'level = "warn"'
    echo '[run]'
    echo 'mutations = ["ER", "IF", "IT", "NR"]'
    echo '[test]'
    echo "timeout = $per_mutant"
    echo '[[per_target]]'
    echo "glob = \"$source\""
    echo "test.cmd = \"$(printf '%s' "$cmd" | sed 's/\\/\\\\/g; s/"/\\"/g')\""
  } >"$dir/mewt.toml"
  rm -f "$dir/mewt.sqlite"
  rc=0
  (cd "$copy" && $stop_after -k 30 "$((limit * 60))s" $wrap mewt run --config "$dir/mewt.toml" "$source") || rc=$?
  (cd "$copy" && mewt results --config "$dir/mewt.toml" --all --format json) >"$dir/results.json"
  jq -r '.results[] | select(.outcome.status != "TestFail" and .outcome.status != "Skipped")
    | [.target.path, (.mutant.line_offset + 1), .mutant.mutation_slug, .outcome.status] | @tsv' \
    "$dir/results.json" >"$dir/survivors.tsv"
  counts=$(jq -r '[.results | group_by(.outcome.status)[] | "\(.[0].outcome.status) \(length)"] | join(", ")' "$dir/results.json")
  case $rc in
    0) ;;
    124 | 137) echo "mutation: $name: stopped after $limit minutes ($counts); the rest is not tested" >&2; status=3; continue ;;
    *) echo "mutation: $name: mewt failed with exit code $rc" >&2; exit 4 ;;
  esac
  echo "$counts" >"$dir/done"
  echo "mutation: $name: $counts; results in $dir"
  if [ -s "$dir/survivors.tsv" ]; then
    echo "mutation: $name: $(wc -l <"$dir/survivors.tsv" | tr -d ' ') mutants survived, listed in $dir/survivors.tsv" >&2
    [ "$status" -ne 0 ] || status=1
  fi
done <"$targets"
[ -n "$found" ] || die "no target ${only:-at all} in $targets"
exit "$status"

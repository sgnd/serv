#!/usr/bin/env bash
# Budgets: the size of a release build of serv and the time `serv version`
# takes to start, held to limits. The limits are in .github/workflows/ci.yml,
# with the reason for each number.
#
#   scripts/budgets.sh head/serv [base/serv]
#
# head/serv and base/serv are release builds (CGO_ENABLED=0 go build -trimpath
# -ldflags="-s -w" ./cmd/serv). With a base build the size may grow at most
# SIZE_GROWTH_MAX_PERCENT over it. A table of the numbers goes to standard
# output, and to $GITHUB_STEP_SUMMARY when that is set.
#
# Limits, from the environment: SIZE_MAX_BYTES, SIZE_GROWTH_MAX_PERCENT,
# START_MAX_MS. Exit 1 when one is exceeded, 2 on wrong input.
#
# Linux only, as in CI: it needs bash 5 ($EPOCHREALTIME), which macOS does not ship.
set -Eeuo pipefail

[ "$(uname -s)" = Linux ] || { echo "budgets: Linux only (bash 5 for \$EPOCHREALTIME)" >&2; exit 2; }
head=${1:?usage: scripts/budgets.sh head/serv [base/serv]}
base=${2:-}
: "${SIZE_MAX_BYTES:?set SIZE_MAX_BYTES}" "${SIZE_GROWTH_MAX_PERCENT:?set SIZE_GROWTH_MAX_PERCENT}" "${START_MAX_MS:?set START_MAX_MS}"
for n in "$SIZE_MAX_BYTES" "$SIZE_GROWTH_MAX_PERCENT" "$START_MAX_MS"; do
  [[ "$n" =~ ^[0-9]+$ ]] || { echo "budgets: limits are whole numbers, not $n" >&2; exit 2; }
done
[ -x "$head" ] || { echo "budgets: $head is not a program" >&2; exit 2; }

size() { wc -c <"$1" | tr -d ' '; }

# start_ms <program>: the median of 21 starts of `serv version`, in
# milliseconds with three decimals, after one start that is not counted
# (the first start reads the file from disk).
start_ms() {
  local i t0 t1 times=()
  "$1" version >/dev/null
  for ((i = 0; i < 21; i++)); do
    t0=$EPOCHREALTIME
    "$1" version >/dev/null
    t1=$EPOCHREALTIME
    times+=("$(awk -v a="$t0" -v b="$t1" 'BEGIN { printf "%.3f", (b - a) * 1000 }')")
  done
  printf '%s\n' "${times[@]}" | sort -n | sed -n 11p
}

head_size=$(size "$head")
head_start=$(start_ms "$head")
fail=0
rows=("| Size of the build | $head_size bytes | at most $SIZE_MAX_BYTES bytes |")
if [ "$head_size" -gt "$SIZE_MAX_BYTES" ]; then fail=1; rows[0]+=" exceeded |"; else rows[0]+=" ok |"; fi
if [ -n "$base" ]; then
  [ -x "$base" ] || { echo "budgets: $base is not a program" >&2; exit 2; }
  base_size=$(size "$base")
  growth=$(awk -v h="$head_size" -v b="$base_size" 'BEGIN { printf "%.2f", (h - b) * 100 / b }')
  row="| Growth over the base build ($base_size bytes) | $growth % | at most $SIZE_GROWTH_MAX_PERCENT % |"
  if awk -v g="$growth" -v m="$SIZE_GROWTH_MAX_PERCENT" 'BEGIN { exit !(g > m) }'; then fail=1; row+=" exceeded |"; else row+=" ok |"; fi
  rows+=("$row")
  rows+=("| Start of the base build, for comparison | $(start_ms "$base") ms | none |  |")
fi
row="| Start of \`serv version\`, median of 21 | $head_start ms | at most $START_MAX_MS ms |"
if awk -v s="$head_start" -v m="$START_MAX_MS" 'BEGIN { exit !(s > m) }'; then fail=1; row+=" exceeded |"; else row+=" ok |"; fi
rows+=("$row")

{
  echo "### Budgets"
  echo
  echo "| Budget | Measured | Limit | |"
  echo "|---|---|---|---|"
  printf '%s\n' "${rows[@]}"
} | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"

if [ "$fail" -ne 0 ]; then
  echo "budgets: a limit is exceeded. Make the change smaller, or raise the limit in its own change with the measurement and the reason." >&2
  exit 1
fi

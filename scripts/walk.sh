#!/usr/bin/env bash
# The walk: the built serv binary taken through each workflow the README and
# the agent skill teach, the way a person types them, on a local chain.
#
#   scripts/walk.sh path/to/serv            needs anvil at $SERV_WALK_RPC
#                                           (default http://127.0.0.1:8545), Go, curl and jq
#
# Linux only, as in CI: it reads file modes with GNU stat and hashes with
# sha256sum. It uses the ports 7377 to 7384 of 127.0.0.1 and stops at once
# when one of them already answers.
#
# Each step prints "walk: <flow>: ok" or stops the walk with the reason and the
# end of the log of what failed. Every server it starts is stopped by its PID
# at the end; its files stay in a folder of its own (mktemp), removed at the end.
#
# Walked: the commands at the door, the reading key, serv run, serv dev with
# the services by hand and serv deploy, serv up in memory, serv up on a chain
# and a second run of it, serv deploy without a node, serv manifest, serv
# verify, serv rollback, a migration step, a second node that the owner named,
# serv host, and rent. Not walked, with the reason:
#   - a compose file: Docker builds its images for linux/riscv64, about a
#     minute and a half under emulation; internal/compose and cmd/serv test it.
#   - serv court: it judges bare RV64IM machine code, and the repository has no
#     such program to hand the binary; internal/court tests it on the chain.
#
# The keys below are those of the first two accounts of every anvil chain,
# published by Foundry. They hold nothing anywhere but a local chain.
set -Eeuo pipefail

[ "$(uname -s)" = Linux ] || { echo "walk: Linux only (GNU stat, sha256sum)" >&2; exit 2; }
serv=${1:?usage: scripts/walk.sh path/to/serv}
serv=$(cd "$(dirname "$serv")" && pwd)/$(basename "$serv")
rpc=${SERV_WALK_RPC:-http://127.0.0.1:8545}
root=$(cd "$(dirname "$0")/.." && pwd)

key0=ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80
account0=0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266
key1=59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d

work=$(mktemp -d "${TMPDIR:-/tmp}/serv-walk.XXXXXX")
pids=()
cleanup() {
  for pid in "${pids[@]}"; do
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  done
  rm -rf "$work"
}
trap cleanup EXIT

# Each actor has its own folder for settings, so its own reading key.
mkdir -p "$work/owner" "$work/friend" "$work/stranger"
as() { local who=$1; shift; XDG_CONFIG_HOME="$work/$who" HOME="$work/$who" "$@"; }

last_log=
fail() {
  echo "walk: FAILED: $*" >&2
  if [ -n "$last_log" ] && [ -f "$last_log" ]; then
    echo "walk: the end of $last_log:" >&2
    tail -n 40 "$last_log" >&2
  fi
  exit 1
}
ok() { echo "walk: $*: ok"; }
# A command that fails where nothing checks it (curl that cannot connect,
# a build) stops the walk with the line it is on.
trap 'fail "line $LINENO: a command failed"' ERR

# free <host:port>...: stops the walk when something answers there already,
# so a leftover server is never walked in place of the one started.
free() {
  local a
  for a in "$@"; do
    if curl -s -o /dev/null --max-time 2 "http://$a/"; then fail "$a already answers: stop what runs there first"; fi
  done
}

# same <what> <got> <want>
same() { [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"; }
# has <what> <text> <part>
has() { case $2 in *"$3"*) ;; *) fail "$1: '$3' is not in: $2" ;; esac; }

# start <name> <command...>: in the background, output in $work/<name>.log
start() {
  local name=$1; shift
  last_log="$work/$name.log"
  "$@" >"$last_log" 2>&1 &
  pids+=("$!")
  started=$!
}
# stop <pid>: TERM, then wait for it
stop() { kill "$1" 2>/dev/null || true; wait "$1" 2>/dev/null || true; }

# wait_http <url> [seconds]: until the address answers at all
wait_http() {
  local i
  for ((i = 0; i < ${2:-120} * 2; i++)); do
    if curl -s -o /dev/null --max-time 2 "$1"; then return 0; fi
    kill -0 "$started" 2>/dev/null || fail "the process stopped before $1 answered"
    sleep 0.5
  done
  fail "$1 did not answer in ${2:-120} seconds"
}
# wait_log <file> <regex> [seconds]: until a line of the log matches
wait_log() {
  local i
  for ((i = 0; i < ${3:-120} * 2; i++)); do
    if grep -qE "$2" "$1"; then return 0; fi
    sleep 0.5
  done
  fail "no line '$2' in $1 after ${3:-120} seconds"
}
# expect_exit <code> <command...>: runs it, output in $work/out and $work/err
expect_exit() {
  local want=$1 rc=0; shift
  "$@" >"$work/out" 2>"$work/err" || rc=$?
  last_log="$work/err"
  [ "$rc" = "$want" ] || fail "'$*' ended with $rc, want $want"
}
# req <method> <url> [body] [curl args...]: prints the status; the body is in $work/body
req() {
  local method=$1 url=$2 body=${3-}
  shift 2; [ $# -eq 0 ] || shift
  if [ -n "$body" ]; then
    curl -sS --max-time 60 -o "$work/body" -w '%{http_code}' -X "$method" --data-binary "$body" "$@" "$url"
  else
    curl -sS --max-time 60 -o "$work/body" -w '%{http_code}' -X "$method" "$@" "$url"
  fi
}
body() { cat "$work/body"; }

# --- The commands at the door
expect_exit 0 "$serv" version
grep -qE '^v[0-9]+\.[0-9]+\.[0-9]+$' "$work/out" || fail "serv version printed: $(cat "$work/out")"
expect_exit 0 "$serv" help
has "serv help" "$(cat "$work/out")" "Usage:"
expect_exit 1 "$serv"
same "serv without a command, last line" "$(tail -n 1 "$work/err")" "serv: no command given"
expect_exit 1 "$serv" nope
same "an unknown command" "$(cat "$work/err")" "serv: unknown command \"nope\"; run 'serv help'"
ok "commands at the door"

# --- The reading key: made once, the same on a second run, kept from others
expect_exit 0 as owner "$serv" key
first=$(cat "$work/out")
[ -n "$first" ] || fail "serv key printed nothing"
expect_exit 0 as owner "$serv" key
same "serv key, a second run" "$(cat "$work/out")" "$first"
file="$work/owner/serv/read.key"
[ -f "$file" ] || fail "serv key made no file at $file"
same "the mode of the reading key file" "$(stat -c %a "$file")" 600
expect_exit 1 env SERV_READ_KEY=not-a-key "$serv" key
has "a wrong SERV_READ_KEY" "$(cat "$work/err")" "SERV_READ_KEY"
expect_exit 0 as friend "$serv" key
cp "$work/out" "$work/friend.pub"
ok "reading key"

# --- serv run: the same program and input take the same steps everywhere
(cd "$root" && GOOS=linux GOARCH=riscv64 CGO_ENABLED=0 go build -trimpath -o "$work/guest" ./internal/rv/testdata/guest)
printf 'one line\nanother line\n' >"$work/input.txt"
expect_exit 0 "$serv" run -input "$work/input.txt" "$work/guest" a b
cp "$work/out" "$work/run1.out"; cp "$work/err" "$work/run1.err"
grep -q '^state: exited with code 0$' "$work/run1.err" || fail "serv run: $(cat "$work/run1.err")"
grep -q '^hash:  [0-9a-f]\{64\}$' "$work/run1.err" || fail "serv run printed no hash: $(cat "$work/run1.err")"
expect_exit 0 "$serv" run -input "$work/input.txt" "$work/guest" a b
cmp -s "$work/out" "$work/run1.out" || fail "serv run: a second run printed something else"
cmp -s "$work/err" "$work/run1.err" || fail "serv run: a second run took other steps or another hash"
expect_exit 0 "$serv" run -input "$work/input.txt" "$work/guest" fail
grep -q '^state: exited with code 3$' "$work/err" || fail "serv run of a program that fails: $(cat "$work/err")"
expect_exit 1 "$serv" run "$work/missing"
ok "serv run"

# The guestbook, built once for every flow below.
(cd "$root/examples/guestbook" && GOOS=wasip1 GOARCH=wasm go build -trimpath -buildmode=c-shared -o "$work/guestbook.wasm" .)

# --- serv dev, the services by hand, and serv deploy
free 127.0.0.1:7377 127.0.0.1:7378
start dev "$serv" dev -addr 127.0.0.1:7378 -services 127.0.0.1:7377 -sql-changes
dev=$started
wait_http http://127.0.0.1:7377/_serv/status
s=http://127.0.0.1:7377/_serv
same "kv put" "$(req PUT "$s/kv/greeting" hello)" 200
same "kv get" "$(req GET "$s/kv/greeting")" 200; same "kv value" "$(body)" hello
same "cache put" "$(req PUT "$s/cache/session?ttl=60" token)" 200
same "cache get" "$(req GET "$s/cache/session")" 200; same "cache value" "$(body)" token
same "queue push" "$(req POST "$s/queue/jobs" 'job 1')" 200
same "queue pop" "$(req POST "$s/queue/jobs/pop")" 200; same "queue item" "$(body)" 'job 1'
same "blob put" "$(req POST "$s/blob" 'file content')" 200
sum=$(printf 'file content' | sha256sum | cut -d' ' -f1)
same "blob address" "$(body)" "$sum"
same "blob get" "$(req GET "$s/blob/$sum")" 200; same "blob content" "$(body)" 'file content'
same "s3 put" "$(req PUT "$s/s3/photos/cat.txt" meow)" 200
same "s3 get" "$(req GET "$s/s3/photos/cat.txt")" 200; same "s3 object" "$(body)" meow
# What changed in the SQL database, for another system and not for visitors.
same "sql table" "$(req POST "$s/sql" '{"sql":"CREATE TABLE note (id INTEGER PRIMARY KEY, text TEXT)"}')" 200
same "sql changes" "$(req GET "$s/sql/changes")" 200
last=$(body | jq .last)
same "sql insert" "$(req POST "$s/sql" '{"sql":"INSERT INTO note (text) VALUES (?)","args":["hello"]}')" 200
same "sql changes after that" "$(req GET "$s/sql/changes?after=$last")" 200
same "the row that changed" "$(body | jq -c '.entries[].rows')" '[{"table":"note","change":"insert","row":1}]'
same "sql changes for a visitor" "$(req GET "http://127.0.0.1:7378/_serv/sql/changes")" 404
expect_exit 0 "$serv" deploy -node http://127.0.0.1:7377 "$work/guestbook.wasm"
has "serv deploy" "$(cat "$work/out")" "deployed, code hash"
expect_exit 1 "$serv" deploy -node http://127.0.0.1:7377 "$work/input.txt"
a=http://127.0.0.1:7378
# New code is tried first: a path it does not answer well leaves all as it is.
expect_exit 0 "$serv" deploy -node http://127.0.0.1:7377 -check /count "$work/guestbook.wasm"
applied=$(curl -sS "$s/status" | jq .applied)
expect_exit 1 "$serv" deploy -node http://127.0.0.1:7377 -check /nothing-here "$work/guestbook.wasm"
has "serv deploy of code that fails its check" "$(cat "$work/err")" "GET /nothing-here with status 404"
same "entries after code that was refused" "$(curl -sS "$s/status" | jq .applied)" "$applied"
same "sign" "$(req POST "$a/sign" hello)" 200; same "sign number" "$(body)" 1
same "an empty message" "$(req POST "$a/sign" '')" 400
same "a call that fails" "$(req POST "$a/crash" x)" 422
same "count after a failed call" "$(req GET "$a/count")" 200; same "count" "$(body)" 1
stop "$dev"
free 127.0.0.1:7377 127.0.0.1:7378
start dev2 "$serv" dev -addr 127.0.0.1:7378 -services 127.0.0.1:7377
dev=$started
wait_http http://127.0.0.1:7377/_serv/status
same "kv after a restart (in memory, lost on exit)" "$(req GET "$s/kv/greeting")" 404
stop "$dev"
ok "serv dev, the services, serv deploy"

# --- serv up in memory, as the README: cd examples/guestbook; serv up
# It builds guestbook.wasm in the example folder; one that was there before stays.
had_wasm=
if [ -e "$root/examples/guestbook/guestbook.wasm" ]; then had_wasm=1; fi
free 127.0.0.1:7378
start up-memory bash -c "cd '$root/examples/guestbook' && exec '$serv' up"
up=$started
wait_http "$a/" 300
same "the site" "$(req GET "$a/")" 200; has "the site" "$(body)" "Guestbook on serv"
same "sign" "$(req POST "$a/sign" 'from serv up')" 200
same "list" "$(req GET "$a/list")" 200; has "list" "$(body)" "from serv up"
same "a first visit" "$(req GET "$a/visit")" 200; same "a first visit" "$(body)" welcome
same "a second visit" "$(req GET "$a/visit" '' -H 'cookie: seen=1')" 200; same "a second visit" "$(body)" "welcome back"
stop "$up"
[ -n "$had_wasm" ] || rm -f "$root/examples/guestbook/guestbook.wasm"
ok "serv up in memory"

# --- serv up on a chain, private, with a reader named
chain="$work/chain"
mkdir -p "$chain"
cp -R "$root/examples/guestbook/site" "$chain/site"
cp "$work/guestbook.wasm" "$work/friend.pub" "$chain/"
write_conf() {
  cat >"$chain/serv.yaml" <<EOF
chain:
  rpc: $rpc
  contract: "$1"
apps:
  guestbook:
    listen: 127.0.0.1:7380
    code: guestbook.wasm
    site: site
    readers: [friend.pub]
EOF
}
write_conf ""
free 127.0.0.1:7380
start up-chain env SERV_KEY=$key0 XDG_CONFIG_HOME="$work/owner" HOME="$work/owner" "$serv" up -f "$chain/serv.yaml"
up=$started
wait_log "$last_log" 'new log contract at 0x[0-9a-fA-F]{40}'
contract=$(grep -oE 'new log contract at 0x[0-9a-fA-F]{40}' "$last_log" | grep -oE '0x[0-9a-fA-F]{40}')
c=http://127.0.0.1:7380
wait_http "$c/" 300
grep -q 'private; who can read it' "$last_log" || fail "serv up did not say who can read the app"
same "sign on the chain" "$(req POST "$c/sign" one)" 200
same "sign on the chain" "$(req POST "$c/sign" two)" 200; same "sign number" "$(body)" 2
stop "$up"

# A second run with the address written in: the code is unchanged, the data is back.
write_conf "$contract"
free 127.0.0.1:7380
start up-chain-2 env SERV_KEY=$key0 XDG_CONFIG_HOME="$work/owner" HOME="$work/owner" "$serv" up -f "$chain/serv.yaml"
up=$started
wait_http "$c/" 300
grep -q 'code unchanged' "$last_log" || fail "a second serv up wrote the code again"
same "count after a second run" "$(req GET "$c/count")" 200; same "count" "$(body)" 2
same "sign on the chain" "$(req POST "$c/sign" three)" 200; same "sign number" "$(body)" 3
stop "$up"
ok "serv up on a chain, and a second run"

# --- serv deploy without a node, to a chain that serv.yaml names, and the
# check of what an app runs: by its owner, and by who has no account.
cat >"$chain/deploy.yaml" <<EOF
chains:
  local:
    rpc: $rpc
    contract: "$contract"
apps:
  guestbook:
    code: guestbook.wasm
    readers: [friend.pub]
  open:
    public: true
    code: guestbook.wasm
    site: site
EOF
# Without -chain the code goes to a node, though serv.yaml there names a chain.
free 127.0.0.1:7377
expect_exit 1 as owner env -C "$chain" SERV_KEY=$key0 "$serv" deploy guestbook.wasm
has "serv deploy without a node and without -chain" "$(cat "$work/err")" "add -chain default"
expect_exit 0 as owner env SERV_KEY=$key0 "$serv" deploy -f "$chain/deploy.yaml" -chain local -app guestbook
has "serv deploy of what is there" "$(cat "$work/out")" "code unchanged"
expect_exit 0 as owner env SERV_KEY=$key0 "$serv" deploy -f "$chain/deploy.yaml" -chain local -app open
has "serv deploy -chain" "$(cat "$work/out")" "open: code deployed"
expect_exit 1 as friend env SERV_KEY=$key1 "$serv" deploy -f "$chain/deploy.yaml" -chain local -app open
has "serv deploy into an app of somebody else" "$(cat "$work/err")" "belongs to"
expect_exit 0 "$serv" manifest "$work/guestbook.wasm"
cp "$work/out" "$work/guestbook.manifest"
has "serv manifest" "$(cat "$work/guestbook.manifest")" "hash $(sha256sum "$work/guestbook.wasm" | cut -d' ' -f1)"
for f in guestbook.wasm guestbook.manifest; do
  expect_exit 0 as stranger "$serv" verify -rpc "$rpc" -contract "$contract" -app open "$work/$f"
  has "serv verify of $f" "$(cat "$work/out")" "runs this code"
  expect_exit 0 as friend "$serv" verify -rpc "$rpc" -contract "$contract" -app guestbook "$work/$f"
done
expect_exit 1 as stranger "$serv" verify -rpc "$rpc" -contract "$contract" -app open "$work/guest"
has "serv verify of other code" "$(cat "$work/err")" "runs other code"
expect_exit 1 as stranger "$serv" verify -rpc "$rpc" -contract "$contract" -app guestbook "$work/guestbook.wasm"
has "serv verify of a private app by a stranger" "$(cat "$work/err")" "the app is private"
expect_exit 1 as stranger "$serv" verify -rpc http://127.0.0.1:1/some-path -contract "$contract" -app open "$work/guestbook.wasm"
has "serv verify with a chain that does not answer" "$(cat "$work/err")" '"http://127.0.0.1:1": '
ok "serv deploy without a node, serv manifest, serv verify"

# --- serv rollback: what it would do first, then the code before is back, and
# the data the newer code wrote stays. The newer code is the same guestbook
# with a section of notes at its end, so its hash is another.
cp "$work/guestbook.wasm" "$work/newer.wasm"
printf '\000\006\004walk1' >>"$work/newer.wasm"
older=$(sha256sum "$work/guestbook.wasm" | cut -d' ' -f1)
expect_exit 0 as owner env SERV_KEY=$key0 "$serv" deploy -f "$chain/deploy.yaml" -chain local -app open "$work/newer.wasm"
has "serv deploy of newer code" "$(cat "$work/out")" "open: code deployed"
back() { as owner env SERV_KEY=$key0 "$serv" rollback -rpc "$rpc" -contract "$contract" -app open "$@"; }
expect_exit 0 back
has "serv rollback names the code" "$(cat "$work/out")" "-to $older"
has "serv rollback says the cost" "$(cat "$work/out")" "costs 2 entries"
expect_exit 0 as stranger "$serv" verify -rpc "$rpc" -contract "$contract" -app open "$work/newer.wasm"
expect_exit 0 back -to "$older" -check /count
expect_exit 0 as stranger "$serv" verify -rpc "$rpc" -contract "$contract" -app open "$work/guestbook.wasm"
expect_exit 0 back -to "$older"
has "a second serv rollback" "$(cat "$work/out")" "nothing was written"
ok "serv rollback"

# --- A migration step: a program of the app, run at the deploy. The manifest
# names it, and serv verify runs the log to know that it worked.
(cd "$root" && GOOS=linux GOARCH=riscv64 CGO_ENABLED=0 go build -trimpath -o "$chain/shaped" ./internal/cgi/testdata/step)
cat >"$chain/step.yaml" <<EOF
chain:
  rpc: $rpc
  contract: "$contract"
apps:
  shaped:
    public: true
    code: shaped
    migrate: [/app, migrate]
    check: /
EOF
expect_exit 0 "$serv" manifest -f "$chain/step.yaml"
cp "$work/out" "$work/shaped.manifest"
has "the manifest of code with a step" "$(cat "$work/shaped.manifest")" "migrate /app"
expect_exit 0 as owner env SERV_KEY=$key0 "$serv" deploy -f "$chain/step.yaml" -chain default
expect_exit 0 as stranger "$serv" verify -rpc "$rpc" -contract "$contract" -app shaped "$work/shaped.manifest"
free 127.0.0.1:7381
start node-step env SERV_KEY=$key0 XDG_CONFIG_HOME="$work/owner" HOME="$work/owner" \
  "$serv" node -rpc "$rpc" -contract "$contract" -app shaped -public -addr 127.0.0.1:7381
node=$started
wait_http http://127.0.0.1:7381/ 300
same "an app after its step" "$(req GET http://127.0.0.1:7381/)" 200; has "the shape of its data" "$(body)" 'has "2"'
stop "$node"
# An app of WebAssembly has the step in its code: notes makes its table there.
(cd "$root/examples/notes" && GOOS=wasip1 GOARCH=wasm go build -trimpath -buildmode=c-shared -o "$chain/notes.wasm" .)
cat >"$chain/notes.yaml" <<EOF
chain:
  rpc: $rpc
  contract: "$contract"
apps:
  notes:
    public: true
    code: notes.wasm
    check: /notes
EOF
expect_exit 0 "$serv" manifest "$chain/notes.wasm"
cp "$work/out" "$work/notes.manifest"
has "the manifest of a module with a step" "$(cat "$work/notes.manifest")" "migrate serv_migrate"
expect_exit 0 as owner env SERV_KEY=$key0 "$serv" deploy -f "$chain/notes.yaml" -chain default
expect_exit 0 as stranger "$serv" verify -rpc "$rpc" -contract "$contract" -app notes "$work/notes.manifest"
free 127.0.0.1:7381
start node-notes env SERV_KEY=$key0 XDG_CONFIG_HOME="$work/owner" HOME="$work/owner" \
  "$serv" node -rpc "$rpc" -contract "$contract" -app notes -public -addr 127.0.0.1:7381
node=$started
wait_http http://127.0.0.1:7381/ 300
same "the table before any note" "$(req GET http://127.0.0.1:7381/notes)" 200; has "the table before any note" "$(body)" '"rows":[]'
same "a note" "$(req POST http://127.0.0.1:7381/notes 'after the step')" 201
stop "$node"
ok "a migration step"

# --- A node of somebody else: refused unless the owner is named, refused
# when the owner did not name its reading key, and the same answers when both hold.
expect_exit 1 env SERV_KEY=$key1 XDG_CONFIG_HOME="$work/friend" HOME="$work/friend" \
  "$serv" node -rpc "$rpc" -contract "$contract" -app guestbook -addr 127.0.0.1:7381
has "a node that does not name the owner" "$(cat "$work/out" "$work/err")" "belongs to"
expect_exit 1 env SERV_KEY=$key1 XDG_CONFIG_HOME="$work/stranger" HOME="$work/stranger" \
  "$serv" node -rpc "$rpc" -contract "$contract" -app guestbook -owner $account0 -addr 127.0.0.1:7381
has "a node the owner did not name" "$(cat "$work/err")" 'replaying the log of "guestbook"'
free 127.0.0.1:7381
start node-friend env SERV_KEY=$key1 XDG_CONFIG_HOME="$work/friend" HOME="$work/friend" \
  "$serv" node -rpc "$rpc" -contract "$contract" -app guestbook -owner $account0 -addr 127.0.0.1:7381
node=$started
wait_http http://127.0.0.1:7381/ 300
same "the site on a second node" "$(req GET http://127.0.0.1:7381/)" 200; has "the site" "$(body)" "Guestbook on serv"
same "count on a second node" "$(req GET http://127.0.0.1:7381/count)" 200; same "count" "$(body)" 3
stop "$node"
ok "a second node"

# --- serv host: many apps in one node, each at its own name
printf 'guestbook\n' >"$work/apps.txt"
free 127.0.0.1:7382
start host env SERV_KEY=$key0 XDG_CONFIG_HOME="$work/owner" HOME="$work/owner" \
  "$serv" host -rpc "$rpc" -contract "$contract" -apps "$work/apps.txt" -addr 127.0.0.1:7382
host=$started
wait_http http://127.0.0.1:7382/ 120
for ((i = 0; i < 120; i++)); do
  code=$(req GET http://127.0.0.1:7382/count '' -H 'Host: guestbook.localhost')
  [ "$code" != 503 ] || { sleep 1; continue; }
  break
done
same "count through serv host" "$code" 200; same "count" "$(body)" 3
same "an app the list does not name" "$(req GET http://127.0.0.1:7382/count '' -H 'Host: other.localhost')" 404
stop "$host"
ok "serv host"

# --- Rent: a token, a rent contract, a payment, and a node that asks rent
rpc_call() {
  curl -sS --max-time 30 -H 'content-type: application/json' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$1\",\"params\":$2}" "$rpc"
}
code=$(tr -d '[:space:]' <"$root/internal/evm/testdata/testtoken.hex")
tx=$(rpc_call eth_sendTransaction "[{\"from\":\"$account0\",\"data\":\"0x$code\",\"gas\":\"0x1e8480\"}]" | jq -r .result)
[[ "$tx" =~ ^0x[0-9a-f]{64}$ ]] || fail "the test token was not sent: $tx"
token=
for ((i = 0; i < 30; i++)); do
  token=$(rpc_call eth_getTransactionReceipt "[\"$tx\"]" | jq -r '.result.contractAddress // empty')
  [ -z "$token" ] || break
  sleep 1
done
[ -n "$token" ] || fail "the test token has no address"
expect_exit 0 env SERV_KEY=$key0 "$serv" rent deploy -rpc "$rpc" -token "$token" -floor 1000 -rate 2500
rent=$(grep -oE 'rent contract at 0x[0-9a-fA-F]{40}' "$work/out" | grep -oE '0x[0-9a-fA-F]{40}')
[ -n "$rent" ] || fail "serv rent deploy: $(cat "$work/out")"
expect_exit 0 env SERV_KEY=$key0 "$serv" rent status -rpc "$rpc" -rent "$rent" -contract "$contract" -app guestbook
has "rent status before a payment" "$(cat "$work/out")" "rent never paid"
expect_exit 1 env SERV_KEY=$key0 "$serv" rent deploy -rpc "$rpc" -token "$token" -floor 1000 -rate 999
expect_exit 0 env SERV_KEY=$key0 "$serv" rent pay -rpc "$rpc" -rent "$rent" -contract "$contract" -app guestbook -hours 2
has "rent pay names the owner first" "$(head -n 1 "$work/out")" "belongs to"
has "rent pay" "$(cat "$work/out")" "paid 5000 for 2 hours"
expect_exit 0 env SERV_KEY=$key0 "$serv" rent status -rpc "$rpc" -rent "$rent" -contract "$contract" -app guestbook
has "rent status after a payment" "$(cat "$work/out")" "rent paid until"
free 127.0.0.1:7383
start node-rent env SERV_KEY=$key0 XDG_CONFIG_HOME="$work/owner" HOME="$work/owner" \
  "$serv" node -rpc "$rpc" -contract "$contract" -rent "$rent" -app guestbook -addr 127.0.0.1:7383
node=$started
wait_http http://127.0.0.1:7383/ 300
same "a paid app" "$(req GET http://127.0.0.1:7383/count)" 200; same "count" "$(body)" 3
stop "$node"
free 127.0.0.1:7384
start node-unpaid env SERV_KEY=$key0 XDG_CONFIG_HOME="$work/owner" HOME="$work/owner" \
  "$serv" node -rpc "$rpc" -contract "$contract" -rent "$rent" -app unpaid -addr 127.0.0.1:7384
node=$started
wait_http http://127.0.0.1:7384/_serv/status 300
same "an app whose rent is not paid" "$(req GET http://127.0.0.1:7384/)" 402
stop "$node"
ok "rent"

echo "walk: every flow passed"

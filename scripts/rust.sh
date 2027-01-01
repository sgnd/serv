#!/usr/bin/env bash
# Apps in Rust: built with the pinned Rust, deployed with the built serv binary
# and compared with the same app in Go, on a local chain.
#
#   scripts/rust.sh path/to/serv            needs anvil at $SERV_WALK_RPC
#                                           (default http://127.0.0.1:8545), Go,
#                                           Rust by rustup, curl and jq
#
# Three things are checked:
#   - `serv up` in examples/guestbook-rust builds the guestbook and serves it
#     with its page;
#   - the guestbook in Go and the one in Rust, each on a node of its own, give
#     the same answers to the same requests: status, content type, cookie, body;
#   - sdk/rust/serv/examples/calls.rs uses every call of the SDK, and each
#     gives what it has to; its migration step runs at the deploy, and when it
#     gives an error the deploy is refused with that error.
# After its requests a second node, of another account, replays the log of each
# app and must come to the same entries, head and hash of the state.
#
# Linux only, as in CI: it uses GNU sed and sha256sum. It uses the ports 7377 to
# 7379 of 127.0.0.1. Every server it starts is stopped by its PID, and its files
# are in a folder of its own, removed at the end.
#
# The keys are those of the first two accounts of every anvil chain, published
# by Foundry. They hold nothing anywhere but a local chain.
set -Eeuo pipefail

[ "$(uname -s)" = Linux ] || { echo "rust: Linux only (GNU sed, sha256sum)" >&2; exit 2; }
serv=${1:?usage: scripts/rust.sh path/to/serv}
serv=$(cd "$(dirname "$serv")" && pwd)/$(basename "$serv")
rpc=${SERV_WALK_RPC:-http://127.0.0.1:8545}
root=$(cd "$(dirname "$0")/.." && pwd)

key0=ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80
account0=0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266
key1=59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d
target=wasm32-wasip1

app=http://127.0.0.1:7378
services=http://127.0.0.1:7377
second=http://127.0.0.1:7379

work=$(mktemp -d "${TMPDIR:-/tmp}/serv-rust.XXXXXX")
pids=()
cleanup() {
  for pid in "${pids[@]}"; do
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  done
  rm -rf "$work"
}
trap cleanup EXIT

last_log=
fail() {
  echo "rust: FAILED: $*" >&2
  if [ -n "$last_log" ]; then
    echo "rust: the end of $last_log:" >&2
    tail -n 40 "$last_log" >&2
  fi
  exit 1
}
trap 'fail "line $LINENO: a command failed"' ERR
ok() { echo "rust: $*: ok"; }
# same <what> <got> <want>
same() { [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"; }

# start <name> <url> <command...>: in the background, until the url answers.
# Something that answers there before is not the server to test.
start() {
  local name=$1 url=$2 i
  shift 2
  if curl -s -o /dev/null --max-time 2 "$url"; then fail "$url already answers: stop what runs there first"; fi
  last_log="$work/$name.log"
  "$@" >"$last_log" 2>&1 &
  started=$!
  pids+=("$started")
  for ((i = 0; i < 600; i++)); do
    if curl -s -o /dev/null --max-time 2 "$url"; then return 0; fi
    kill -0 "$started" 2>/dev/null || fail "$name stopped before $url answered"
    sleep 0.5
  done
  fail "$url did not answer in 300 seconds"
}
stop() { kill "$1" 2>/dev/null || true; wait "$1" 2>/dev/null || true; }

# ask <method> <path> [curl args...]: prints the request and its answer: the
# status, the headers an app sets, and the body.
ask() {
  local method=$1 path=$2 status
  shift 2
  status=$(curl -sS --max-time 60 -D "$work/headers" -o "$work/body" -w '%{http_code}' -X "$method" "$@" "$app$path")
  echo "== $method $path: $status"
  tr -d '\r' <"$work/headers" | grep -iE '^(content-type|set-cookie|x-one|x-two):' || true
  cat "$work/body"
  echo
}

contract=
# on_two_nodes <app> <file> <requests>: deploys the file as an app of its own,
# runs the function <requests> with its output in $work/<app>.answers, and has
# a second node replay the log.
on_two_nodes() {
  local name=$1 file=$2 requests=$3 first other
  start "$name-node" "$services/_serv/status" env SERV_KEY=$key0 XDG_CONFIG_HOME="$work/first" HOME="$work/first" \
    "$serv" node -rpc "$rpc" -contract "$contract" -app "$name" -public -addr 127.0.0.1:7378 -services 127.0.0.1:7377
  first=$started
  if [ -z "$contract" ]; then
    contract=$(grep -oE 'new log contract at 0x[0-9a-fA-F]{40}' "$last_log" | grep -oE '0x[0-9a-fA-F]{40}')
  fi
  "$serv" deploy -node "$services" "$file"
  "$requests" >"$work/$name.answers"

  start "$name-second-node" "$second/_serv/status" env SERV_KEY=$key1 XDG_CONFIG_HOME="$work/second" HOME="$work/second" \
    "$serv" node -rpc "$rpc" -contract "$contract" -app "$name" -owner $account0 -public -addr 127.0.0.1:7379
  other=$started
  curl -sS "$app/_serv/status" >"$work/first.json"
  curl -sS "$second/_serv/status" >"$work/second.json"
  jq -e '.applied > 1 and (.root | test("^[0-9a-f]{64}$"))' "$work/first.json" >/dev/null || fail "the status of the first node: $(cat "$work/first.json")"
  same "the state of $name on a second node" "$(jq -cS . "$work/second.json")" "$(jq -cS . "$work/first.json")"
  stop "$other"
  stop "$first"
  ok "$name on two nodes, state $(jq -r .root "$work/first.json")"
}

mkdir -p "$work/first" "$work/second"

# --- serv up, as the README: it builds the app too
diff -r "$root/examples/guestbook/site" "$root/examples/guestbook-rust/site" || fail "the pages of the two guestbooks differ"
start up "$app/" bash -c "cd '$root/examples/guestbook-rust' && exec '$serv' up"
up=$started
ask GET / >"$work/up.answers"
grep -q 'Guestbook on serv' "$work/up.answers" || fail "serv up does not serve the page: $(cat "$work/up.answers")"
ask POST /sign -d 'from serv up' >"$work/up.answers"
same "sign" "$(sed -n 1p "$work/up.answers") $(tail -n 1 "$work/up.answers")" "== POST /sign: 200 1"
stop "$up"
ok "serv up in examples/guestbook-rust"

# --- The two guestbooks
cp "$root/examples/guestbook-rust/target/$target/release/guestbook.wasm" "$work/rust.wasm"
(cd "$root/examples/guestbook" && GOOS=wasip1 GOARCH=wasm go build -trimpath -buildmode=c-shared -o "$work/go.wasm" .)

printf 'h\303\251 \377\n two lines' >"$work/bytes" # a letter of two bytes, a byte that is no UTF-8, a line end
printf '%280s' x >"$work/280"
printf '%281s' x >"$work/281"
guestbook() {
  ask GET /count
  ask GET /list
  ask POST /sign -d hello
  ask POST /sign --data-binary "@$work/bytes"
  ask POST /sign -d ''
  ask POST /sign --data-binary "@$work/280"
  ask POST /sign --data-binary "@$work/281"
  ask POST /crash -d x
  ask GET /count
  ask GET '/count?a=b'
  ask GET /list
  ask GET /visit
  ask GET /visit -H 'cookie: seen=1'
  ask GET /visit -H 'cookie: seen=2'
  ask GET /sign
  ask PUT /count -d 7
  ask GET /nothing
}
on_two_nodes guestbook-go "$work/go.wasm" guestbook
on_two_nodes guestbook-rust "$work/rust.wasm" guestbook
# A line of the list begins with the time of its block, which is not the same
# in two runs. Everything else is.
for name in guestbook-go guestbook-rust; do
  LC_ALL=C sed -E 's/^[0-9]{10} ([0-9a-f]{40} )/TIME \1/' "$work/$name.answers" >"$work/$name.compared"
done
diff -a -u "$work/guestbook-go.compared" "$work/guestbook-rust.compared" || fail "the two guestbooks answer differently"
# Two apps that fail alike are the same too: this is what they have to say.
sender=$(tr 'A-F' 'a-f' <<<"${account0#0x}")
grep -aqx "TIME $sender hello" "$work/guestbook-rust.compared" || fail "the message is not in the list: $(cat "$work/guestbook-rust.compared")"
same "the answers by status" \
  "$(grep -a '^== ' "$work/guestbook-rust.compared" | grep -oE '[0-9]{3}$' | tr '\n' ' ')" \
  "200 200 200 200 400 200 400 422 200 200 200 200 200 200 404 404 404 "
same "the count after the call that failed" "$(grep -a -A2 '^== GET /count?a=b' "$work/guestbook-rust.compared" | tail -n 1)" 3
ok "the guestbook in Rust answers as the one in Go"

# --- Every call of the SDK
(cd "$root/sdk/rust/serv" && cargo build --release --locked --offline --target "$target" --example calls)
calls_wasm="$root/sdk/rust/serv/target/$target/release/examples/calls.wasm"
calls() {
  ask GET /step
  curl -sSf -o /dev/null -X PUT --data-binary 'not now' "$services/_serv/kv/fail"
  if "$serv" deploy -node "$services" "$calls_wasm" >"$work/refused" 2>&1; then fail "code whose migration step gives an error is deployed"; fi
  grep -q 'not now' "$work/refused" || fail "the refusal does not say the error of the step: $(cat "$work/refused")"
  ask GET /step
  ask POST /write --data-binary 'the body'
  ask GET /read
  ask GET '/echo?a=%20b' -H 'accept: text/x'
  ask GET /split
}
on_two_nodes calls "$calls_wasm" calls
text='content-type: text/plain; charset=utf-8'
sum=$(printf 'file content' | sha256sum | cut -d' ' -f1)
nobody=0000000000000000000000000000000000000000
cat >"$work/want" <<EOF
== GET /step: 200
$text
$nobody

== GET /step: 200
$text
$nobody

== POST /write: 200
$text
body the body
get none -
get one
get long true
get gone -
get bytes bytes
keys 300 true
key list/a-name-of-some-size/298
key list/a-name-of-some-size/299
keys none 0
cache none -
cache cached
queue first
queue long true
queue none -
blob $sum file content
blob none -
sql created
sql {"changes":1,"last_insert_rowid":1}
sql {"columns":["i","f","s","n","b"],"rows":[[7,1.5,"say \"hi\" \\\\ \n\u0001 é",null,1]]}
sql failed: argument 1 is not a finite number
sql failed: no such table: nowhere
sender $sender
now TIME

== GET /read: 200
$text
get one
cache cached
queue third
sql {"columns":["s"],"rows":[["say \"hi\" \\\\ \n\u0001 é"]]}
sender 0000000000000000000000000000000000000000

== GET /echo?a=%20b: 201
$text
x-one: 1
x-two: 2
a=%20b Some("text/x")

== GET /split: 500
$text
the app set a header with a control character

EOF
# Not compared: the case of the names of headers, the time, and what SQLite
# says around the reason.
sed -E -e 's/^(Content-Type|X-One|X-Two):/\L&/' -e 's/^now [0-9]{10}$/now TIME/' \
  -e 's/^sql failed: .*(no such table: nowhere).*/sql failed: \1/' "$work/calls.answers" >"$work/calls.compared"
diff -u "$work/want" "$work/calls.compared" || fail "a call of the SDK gives something else"
ok "every call of the SDK"

echo "rust: all passed"

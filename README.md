# serv

Run apps and what they need (database, cache, queue, object storage) with a blockchain as their home instead of a server you keep alive. EVM chains first.

serv keeps one ordered log of writes per app on the chain, the app's code included. A node, any computer running `serv`, replays the log into the state of the app and its services. A node keeps nothing the chain cannot give back, so any node replaces any other. [The design, the goal and the limits](docs/design.md).

**State: v0.1.0, early.** Checked on a local EVM chain only. Do not put anything of value on it.

## Try it

Needs Go 1.27 or newer.

### On a chain held in memory

```sh
go run ./cmd/serv dev
```

```sh
curl -X PUT -d 'hello' http://127.0.0.1:7378/kv/greeting
curl http://127.0.0.1:7378/kv/greeting

curl -X PUT -d 'token' 'http://127.0.0.1:7378/cache/session?ttl=60'
curl -X POST -d 'job 1' http://127.0.0.1:7378/queue/jobs
curl -X POST http://127.0.0.1:7378/queue/jobs/pop

curl -X POST -d 'file content' http://127.0.0.1:7378/blob    # prints the address
curl http://127.0.0.1:7378/status                            # entries applied, log head, state root
```

### An app

An app is a WebAssembly module. The example is a guestbook written in Go with [the SDK](sdk/go/serv/serv.go).

```sh
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o guestbook.wasm ./examples/guestbook
go run ./cmd/serv deploy guestbook.wasm

curl -X POST -d 'hello' http://127.0.0.1:7378/app/sign    # a write: goes to the log
curl http://127.0.0.1:7378/app/list                       # a question: answered by the node
```

### On an EVM chain

Start a local chain (`anvil`, from Foundry), then a node. The account's private key is read from `SERV_KEY`; it pays for every write.

```sh
SERV_KEY=<private key> go run ./cmd/serv node -rpc http://127.0.0.1:8545 -app guestbook
```

The first run puts the log contract on the chain and prints its address. A second node on another computer, with its own account, follows the same app:

```sh
SERV_KEY=<another key> go run ./cmd/serv node -rpc http://127.0.0.1:8545 -contract <address> -app guestbook -addr 127.0.0.1:7379
```

It replays the log and answers the same reads. It cannot write until the owner allows its account in the contract.

## Layout

| Path | What |
|---|---|
| `cmd/serv` | The command line |
| `internal/chain` | The seam to a chain, and the in-memory chain |
| `internal/evm` | The EVM chain: JSON-RPC, transactions, the contract's bytecode |
| `internal/state` | The deterministic state machine behind every service |
| `internal/wasm` | The runtime for apps |
| `internal/node` | A node: follows the log, serves reads, sends writes |
| `sdk/go/serv` | What an app written in Go imports |
| `examples/guestbook` | A small app |
| `contracts/` | The log contract and its tests |
| `docs/design.md` | The design |

## Checks

```sh
go vet ./... && go test -race ./...
```

The contract, and the Go tests against a real chain, need Foundry (`forge`, `anvil`):

```sh
forge test
anvil &
SERV_TEST_RPC=http://127.0.0.1:8545 go test ./internal/evm
```

After a change to `contracts/ServLog.sol`, run `forge build` and copy the new bytecode into `internal/evm/servlog.hex`; `TestBytecodeMatchesTheBuild` fails until you do.

## License

AGPL-3.0. See [LICENSE](LICENSE).

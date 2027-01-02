# AGENTS.md

For AI agents and people who change this repository. How Serv works: [docs/design.md](docs/design.md). What runs on it: [docs/compatibility.md](docs/compatibility.md), the one list; do not repeat it elsewhere. How to use Serv: [skills/serv/SKILL.md](skills/serv/SKILL.md).

## Rules of the code

- Every node must come to the same state from the same log. Nothing that decides an answer, a count of steps, a stop or a hash may depend on the order of a map, the clock or the kind of the computer, a cache, or whether a machine was copied.
- Work has a price in steps. A step is about 10 ns: 64 plain instructions of WebAssembly; the RISC-V machine interprets, and takes longer for one. New work in `internal/rv` or `internal/wasm` gets a price and a line in its price benchmark. A number that more than one runtime pays or obeys, such as the limit of a request and the prices of SQL and of a write, is written once, in `internal/state/price.go`; the prices of the RISC-V machine that WebAssembly apps pay too are `rv.CallSteps`, `rv.PageSteps` and `rv.BytesAStep`.
- What a program can make a node hold in memory has a limit.
- No code for older versions: rename, and change every caller in the same change.
- A new dependency needs a reason in the description of the change.

## Checks

```sh
gofmt -l cmd internal sdk examples
go vet ./...
go test ./...
(cd sdk/rust/serv && cargo fmt --check)
(cd examples/guestbook-rust && cargo fmt --check)
```

Tests with a chain, a Redis, a container image or the official RISC-V tests are skipped unless a variable names it, or `forge build` ran; the message of the skip says which. CI runs on two kinds of processors. CI also scans for secrets: the new commits of a pull request, and on a push to `main` or a `v*` tag those since the last `v*` tag (`sh scripts/secret-scan.sh origin/main HEAD` scans those of a branch).

The help text, the errors at the door and the agent skill are held to the command by `cmd/serv/contract_test.go` and the golden files in `cmd/serv/testdata`. A change to that output is written anew with `go test ./cmd/serv -run TestOutput -update`; say it in the description. The manifest is a contract too (`TestTheManifest`): another line in it is a new form, with the next number in its first line.

`TestTheSameOnEveryComputer`, `TestOneStateOnEveryComputer`, `TestOneStateOfWhatRanOut`, `TestOneStateOfBlobsInParts` and `TestOneOutcomeOfWebAssemblyOnEveryComputer` compare with fixed values, and `TestTheRewriteIsAPureFunction` with fixed hashes of rewritten code. When one changes, nodes of the old and the new version do not agree on a log: say so in the description, and take a new version.

## Where things are

| Folder | What |
|---|---|
| `cmd/serv` | The command |
| `internal/node` | A node: follows the log, answers requests |
| `internal/state` | The state machine: the log in, the state of all services out |
| `internal/rv` | The RISC-V machine and the system calls of Linux |
| `internal/cgi` | Packages of Linux programs, and the servers in them |
| `internal/image`, `internal/compose` | Container images and compose files |
| `internal/wasm` | WebAssembly apps |
| `internal/sqldb`, `internal/wire` | SQL; the protocols of Redis and Postgres |
| `internal/chain`, `internal/evm` | The log, and the EVM chain it is on |
| `internal/court`, `contracts` | Disputes; the contracts |
| `sdk`, `examples` | What apps use, in Go and in Rust; apps to try. A new host call goes into both SDKs and into `sdk/rust/serv/examples/calls.rs` |
| `third_party/sqlite` | SQLite as WebAssembly, used in place of the published module |

# serv

Run apps and what they need (database, cache, queue, object storage) with a blockchain as their home instead of a server you keep alive. EVM chains first.

serv keeps one ordered log of writes per app on the chain, the app's code included. A node, any computer running `serv`, replays the log into the state of the app and its services. A node keeps nothing the chain cannot give back, so any node replaces any other. [The design, the goal and the limits](docs/design.md).

**State: v0.6.0, early.** Checked on a local EVM chain only. Do not put anything of value on it.

What runs on serv today, and what does not yet: [docs/compatibility.md](docs/compatibility.md).

## Try it

Needs Go 1.27 or newer.

### One file, one command

`serv up` reads a file that names the app, its code and its static site, much as a compose file does. The example is a guestbook: a static page, a dynamic site written in Go, and its data.

```sh
cd examples/guestbook
go run ../../cmd/serv up
```

Open http://127.0.0.1:7378. The page comes from the static site, the list and the form from the app's code, and all of it was read from the log.

[`serv.yaml`](examples/guestbook/serv.yaml):

```yaml
apps:
  guestbook:
    listen: 127.0.0.1:7378
    build: [go, build, -trimpath, -buildmode=c-shared, -o, guestbook.wasm, .]
    build_env: [GOOS=wasip1, GOARCH=wasm]
    code: guestbook.wasm
    site: site
```

| Key | What |
|---|---|
| `apps` | One entry per app; the key is the app's name. Each app gets its own node and its own log |
| `listen` | Address the app's node listens on |
| `build`, `build_env` | Command that builds the code, and extra environment for it |
| `code` | The WebAssembly file of the app |
| `site` | Folder of the static site |
| `chain` | `rpc` and `contract` of an EVM chain. Absent: a chain held in memory, lost on exit |

Run `serv up` again after a change: only files and code that changed are written.

### On an EVM chain

Start a local chain (`anvil`, from Foundry) and add it to `serv.yaml`:

```yaml
chain:
  rpc: http://127.0.0.1:8545
  contract: ""
```

The private key of the account that pays for writes is read from `SERV_KEY`:

```sh
SERV_KEY=<private key> go run ../../cmd/serv up
```

The first run puts the log contract on the chain and prints its address; write it into `contract`. A second node on another computer, with its own account, needs only that address:

```sh
SERV_KEY=<another key> go run ./cmd/serv node -rpc http://127.0.0.1:8545 -contract <address> -app guestbook -addr 127.0.0.1:7379
```

It replays the log and serves the same site and the same answers. It cannot write until the owner allows its account in the contract.

### The services by hand

Every path outside `/_serv/` belongs to the app. The services are under `/_serv/`:

```sh
curl -X PUT -d 'hello' http://127.0.0.1:7378/_serv/kv/greeting
curl http://127.0.0.1:7378/_serv/kv/greeting

curl -X PUT -d 'token' 'http://127.0.0.1:7378/_serv/cache/session?ttl=60'
curl -X POST -d 'job 1' http://127.0.0.1:7378/_serv/queue/jobs
curl -X POST http://127.0.0.1:7378/_serv/queue/jobs/pop

curl -X POST -d 'file content' http://127.0.0.1:7378/_serv/blob    # prints the address
curl http://127.0.0.1:7378/_serv/status                            # entries applied, log head, state root
```

### Writing an app

An app is a WebAssembly module. In Go it uses [the SDK](sdk/go/serv/serv.go): a `GET` is a question the node answers from its state; every other method is written to the chain first, then run by every node. See [the guestbook](examples/guestbook/main.go).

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
| `examples/guestbook` | A small app: static page, dynamic site, `serv.yaml` |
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

## An app that lives in contracts only

An app can also live on the chain with no node of its own. Its pages are
stored as contract code, its logic is a contract, and a read is a free call
answered by the chain's own nodes.

```sh
forge build examples/guestbook-onchain/Guestbook.sol -o examples/guestbook-onchain/out
cd examples/guestbook-onchain
SERV_KEY=<private key> serv up        # deploys the contract, publishes the site, then exits
serv open -rpc <url> -contract <address> -allow "sign(string)"
```

`serv up` leaves nothing running. `serv open` is a client on your own device,
as a browser is: it reads the app from the chain and shows it at a local
address. With `SERV_KEY` set it signs the calls you name with `-allow`, and
no others: the page is code from the chain and is not trusted with your
account. `-max-cost` caps what one transaction may cost and `-chain-id`
refuses a node of another chain.

What this mode cannot do yet: check the chain's answers with a light client
(it trusts the RPC node you name), and anything the EVM itself cannot do,
such as long computations or private data. `docs/design.md` says which mode
fits which app.

## SQL

Every app on a node has a SQL database (SQLite). A write is an entry of the
log, so every node ends with the same database file, byte for byte.

```sh
curl -d '{"sql":"CREATE TABLE note (id INTEGER PRIMARY KEY, text TEXT)"}' localhost:7378/_serv/sql
curl -d '{"sql":"INSERT INTO note (text) VALUES (?)","args":["hello"]}'    localhost:7378/_serv/sql
curl -d '{"sql":"SELECT * FROM note"}'                                      localhost:7378/_serv/sql/query
```

SQL whose result would differ between nodes is refused: `random()`, the date
and time functions (use `now()`, the time of the block), `PRAGMA`, `ATTACH`.
Not there yet: SQL from inside an app's code, and a limit on how long one
statement may run.

## The machine and the court

serv has its own computer: a RISC-V machine written from scratch in
`internal/rv`. It has no clock, no random source and no devices, so the
same program with the same input takes the same steps on every computer,
and the whole machine has one hash.

It runs ordinary Linux programs, unchanged. There is no Linux kernel
inside: the machine answers the program's system calls itself. Threads take
turns in an order fixed by the count of steps, and the clock counts steps,
so a program with threads and timers still runs the same everywhere.

```sh
GOOS=linux GOARCH=riscv64 CGO_ENABLED=0 go build -o app .   # any Go program
serv run -input request.txt app arg1 arg2   # prints what the program prints;
                                            # steps, exit code and hash go to stderr
```

Standard input is the input of the run; standard output and standard error
are its output. In the tests a Go program with goroutines, locks, SHA-256,
JSON, floating point and the garbage collector prints the same in the
machine as on a real computer, and two runs are the same machine at every
point compared.

### An ordinary web program as an app

An app can be an ordinary Linux program that knows nothing about serv. The
node starts it once for every request, the way a web server starts a CGI
program: the request is in the environment and on standard input, the
answer goes to standard output. The files the program reads and writes are
the app's data, so they live on the chain.

```sh
cd examples/guestbook-linux    # a net/http handler that appends to a file
serv up                        # builds it for Linux on RISC-V, deploys, serves
curl -X POST -d 'hello' http://127.0.0.1:7379/sign
curl http://127.0.0.1:7379/list
```

In Go, `cgi.Serve(handler)` from the standard library is all it takes. The
block time and the sender of a request are in `SERV_TIME` and `SERV_SENDER`.
A request may take 50 million steps (about five seconds; bytes read and written count too). A program that fails or runs longer
changes nothing.

Not there yet for Linux programs: a program that stays running between
requests, the network, folders that can be listed, files above 1 MiB,
programs that are not statically linked, vector instructions, and a float
rounding mode other than the default. Random bytes a program asks for are
the same in every run (every node must be able to repeat it): a program
must not make secrets from them. A system call the machine does not know answers "not
there". About 10 million steps a second: far slower than a real processor.

A node answers for its results on the chain. It posts the hash of the
result with a stake; any other node that ran the same program and got
another result challenges it. The two halve the run until one step is left,
and a contract takes that step itself. The wrong side loses its stake.

```sh
SERV_KEY=<key> serv court deploy -rpc <url> -stake <wei>
SERV_KEY=<key> serv court post   -rpc <url> -court <address> program.bin
SERV_KEY=<key> serv court watch  -rpc <url> -court <address> program.bin
SERV_KEY=<key> serv court defend -rpc <url> -court <address> -id <claim> program.bin
```

`watch` follows every claim about the program at the same time, and
`defend` goes on answering for a claim after `post` was stopped.

The court has no owner, and its rules cannot change after it is deployed.

Early: the court judges bare machine code only (RV64IM). A Linux program
runs in the machine, but the contract that takes one step does not know
Linux mode yet, so its result cannot be disputed on the chain. All of this
is checked on a local chain only.

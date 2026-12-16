# serv

Run apps and their services (database, cache, queue, object storage) on a blockchain instead of on servers you keep alive. EVM chains first.

serv keeps one ordered log of writes per app on the chain. Nodes replay the log into the state of every service, so any node can replace any other. [How it works, and what it cannot do](docs/design.md).

**State: v0.0.1, early.** The services run on a chain held in memory. The EVM adapter and the runtime for whole apps are not built yet.

## Try it

Needs Go 1.27 or newer.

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

## Layout

| Path | What |
|---|---|
| `cmd/serv` | The command line |
| `internal/chain` | The seam to a chain, and the in-memory chain |
| `internal/state` | The deterministic state machine behind every service |
| `internal/node` | A node: follows the log, serves reads, sends writes |
| `contracts/ServLog.sol` | The log contract (not compiled or tested yet) |
| `docs/design.md` | The design |

## Checks

```sh
go vet ./... && go test -race ./...
```

## License

AGPL-3.0. See [LICENSE](LICENSE).

# Design

serv runs apps and the services they need (database, cache, queue, object storage) on a blockchain instead of on servers you keep alive. This file says how, what works today, and what serv cannot do.

## The idea: the chain is the log

Docker did not make every OS the same. It put one small contract between the app and the OS. serv does the same with a chain.

- A chain is slow and costly at computing and storing. It is very good at one thing: giving everyone the same ordered list of records that nobody can change.
- A database, a cache, a queue and an object store are each a state machine: apply the same writes in the same order and you get the same state.
- So serv keeps only the ordered list of writes (the log) on the chain. Nodes read the log and compute the state. The app and its services run on the nodes, not inside the EVM.

| Part | Where it lives | What it does |
|---|---|---|
| Log | On the chain, one per app (`contracts/ServLog.sol`) | Orders the writes. Stores one hash and one counter per app; the data is in events |
| State machine | In every node (`internal/state`) | Turns the log into the state of all services. Deterministic |
| Node | Any machine (`internal/node`) | Follows the log, serves reads, sends writes. Holds nothing that the chain cannot rebuild |
| Chain adapter | `internal/chain` | The only code that knows which chain it is |

What this gives:

- **No server to keep.** A node is disposable. A new node replays the log and reaches the same state root as every other node.
- **Any EVM chain.** The contract uses only `sha256`, events and two storage slots per app. Moving chains means a different adapter setting, not a different app.
- **Reads are free and fast.** They come from a node's memory. Only writes cost gas and wait for a block.
- **Nobody can rewrite history.** A node checks the entries it reads against the head hash on the chain.

## Services

All services are views of one flat map inside the state machine.

| Service | Replaces | Operations today |
|---|---|---|
| Key-value | A simple database | set, get, delete |
| Cache | Redis with TTL | set with TTL, get. Expiry is counted in block time, so every node agrees |
| Queue | A job queue | push, pop (first in, first out; each message is given to exactly one pop), length |
| Blob | Object storage | put, get by SHA-256 |

## What serv cannot do, and what it costs

- **Every write is a transaction.** It costs gas and takes one block (about 0.2 to 2 seconds on a layer 2, 12 seconds on Ethereum). serv fits apps with modest write volume, not a high-traffic write path.
- **Everything in the log is public.** Private data must be encrypted before it is written (planned).
- **An app must be deterministic.** No wall clock, no random numbers, no network calls inside the state machine. Outside effects go through an outbox that nodes carry out (planned).
- **Log data lives in events, not contract storage.** Other contracts cannot read it, and a node needs an RPC provider that keeps old logs.
- **A reader trusts the node it asks**, until state roots are checked on the chain (planned). Running your own node removes that trust.
- **Signatures are the chain's own (secp256k1), not post-quantum.** That waits on the chains.

## State today

Version 0.0.1, checked on a chain held in memory:

- the log rules, the four services, one node with an HTTP API, `serv dev`;
- tests: nodes on one log reach the same root, a fresh node replays to the same root, a tampered log is refused, bad entries change nothing.

Not done yet: the EVM adapter, a compiled and tested contract, and the runtime for whole apps (WebAssembly). `contracts/ServLog.sol` is written but has not been compiled or run.

## Next

1. EVM adapter: read `Appended` events, send `append` transactions, test on a local chain.
2. App runtime: an app is a WebAssembly module that calls the services; an image is the module plus a manifest, addressed by its hash and registered on the chain.
3. SQL: SQLite inside the state machine.
4. State roots on the chain, snapshots, and proofs for reads.

# Design

## Goal

No conventional server. Everything people run on servers today (containers and clusters of them, a compose file, dynamic sites, static sites, databases, caches, queues, object storage) runs with a blockchain as its home. EVM chains first.

"No server" means: nobody rents, patches or guards a machine that holds the app. It cannot mean "no computer": an EVM chain only runs EVM bytecode, and it is far too small and costly for a database or a web app (24 KB of code per contract, gas for every step and every stored byte, no network access). Something else must do the computing. In serv that something is a **node**: any computer that runs the `serv` program. A node is disposable, because it keeps nothing the chain cannot give back.

## The idea: the chain is the log

Think of a recipe book nobody can change, and cooks. Any cook who follows the same recipes gets the same dish. Lose a cook, and a new one reads the book.

- The **chain** is the book. It keeps one ordered list of writes (the log) per app: "store X", "push job Y", "here is the app's code", "request Z for the app".
- A **node** is a cook. It reads the log from the start and computes the state of every service and of the app. Two nodes that read the same log hold the same state, byte for byte.
- The app's code is in the log too. A new node needs only the chain's address to run the app.

| Part | Where | What it does |
|---|---|---|
| Log | On the chain (`contracts/ServLog.sol`) | Orders the writes. Stores one hash and one counter per app; the data is in events. Only accounts the owner allowed may write |
| State machine | In every node (`internal/state`) | Turns the log into the state of all services. Deterministic |
| App runtime | In every node (`internal/wasm`) | Runs the app, a WebAssembly module, for each request in the log |
| Node | Any computer (`internal/node`) | Follows the log, answers reads, sends writes |
| Chain adapter | `internal/evm`, `internal/chain` | The only code that knows which chain it is |

What this gives:

- **Any EVM chain.** The contract needs only `sha256`, events and two storage slots per app. This is the "Docker" part: the app does not change when the chain does.
- **Any node replaces any other.** Checked: a second node with another account read the chain and reached the same state root.
- **Reads are free and fast** (from a node's memory). Only writes cost gas and wait for a block.
- **History cannot be rewritten.** A node checks every entry against the head hash in the contract.
- **A failed request changes nothing**, on every node alike.

## What works today (v0.6.0)

Checked on a local EVM chain (anvil), with and without a base fee:

| Thing | State |
|---|---|
| Log contract, compiled and tested (5 tests) | works |
| Key-value, cache with TTL, queue, blob | works |
| An app in WebAssembly, deployed through the log | works (example: `examples/guestbook`, written in Go) |
| Static site: files as blobs in the log, served by any node | works |
| Dynamic site: the app answers HTTP at `/`; a GET is a question, any other method goes to the log | works. The app sees method, path, query and body, not headers |
| One file and one command (`serv.yaml`, `serv up`), several apps in one file; a second run writes only what changed | works |
| Two nodes with different accounts on one chain agree | works |
| An account that is not a writer is refused by the chain | works |
| An app that lives in contracts only: pages stored as contract code, logic in a contract, `serv up` deploys and exits, `serv open` reads it from the chain on the user's device | works (example: `examples/guestbook-onchain`). The client trusts the RPC node it is given |

Not checked: a public test network or main network, more than two nodes, load.

## Two layers, one deploy file

The goal is an app with no machine that someone owns and an attacker can take.
Two layers reach it, and `serv.yaml` names apps of both:

| Layer | Where the app runs | Fits | State |
|---|---|---|---|
| Contract layer | Inside the EVM chain itself. Reads are free calls answered by the chain's nodes; writes are transactions | Sites, small apps, anything whose logic and data fit contracts | works on a local chain |
| Machine layer | On the serv network: nodes anyone may join with a stake. They run the app in a deterministic machine and post the hash of its state to the EVM chain. A node that posts a wrong hash is proven wrong on the chain, one machine step at a time, and loses its stake | SQL, containers, long computations, anything the EVM cannot do | the node and its log work; stake, hashes on the chain and disputes are not built |

The machine layer is not a server beside the chain. Its nodes hold no
authority: the EVM chain orders the writes and settles every dispute, and
any node can be replaced by another that replays the log.

The hardest part of the machine layer is that unchanged Linux software must
give the same result on every node. A probe on 2026-12-17 showed it can:
ordinary Ubuntu RISC-V programs, run twice in a deterministic RISC-V
machine, ended in the same hash of the whole machine, with the clock and
the random source fixed by the machine. That probe used an existing
emulator; it is not part of serv.

serv's own machine has started in `internal/rv`: a RISC-V computer (RV64IM)
written from scratch. It has no clock, no random source and no devices. Its
input is placed in memory before it starts and its output is the memory it
names when it exits. Its whole state (registers and a Merkle tree over 4 GiB
of memory) has one hash, and a program that breaks the rules halts with the
same fault everywhere.

`contracts/ServStep.sol` is the same machine written a second time, as a
contract: the judge of one step. Given the state without the memory, and
proofs of the one to three leaves of memory a step touches, it takes that
step on the EVM chain and returns the hash before and after. So:

1. Two nodes that disagree about a run of any length exchange hashes and
   find the first step they disagree on (9 questions for 300 steps in the
   tests; about 40 for a trillion).
2. The contract runs that one step. Whoever's hash it does not give is wrong.

Checked on a local chain: two whole programs and 3,786 single instructions
(every operation with operands at the edges; loads and stores of every size,
across leaves and pages, at and past the end of memory) give the same hash
in Go and in the contract, and a changed proof is refused. Breaking one
operation in Go on purpose made the comparison fail.

`contracts/ServCourt.sol` is the game around the judge. A node posts "the
machine with hash A has hash B after N steps" with a stake. Anyone may
challenge with the same stake; the two halve the run on the chain until one
step is left, and the judge takes it. The wrong side loses its stake to the
other, and so does a side that stops answering. A claim that wins a dispute
is not final yet (the challenger may have been a friend who lost on
purpose): it is final only after a whole window with no challenge. The
court has no owner and no way to change its rules.

`internal/court` is the node's side of it: `serv court post` runs a program,
posts the result and answers challenges; `serv court watch` runs the same
program and challenges a node that posted another result. On a local chain
the two settle a wrong result by themselves, with no person involved.

The watcher follows all claims about its program at once and makes one move
a claim each round, so a slow game cannot hide another claim; it also ends
a game of others that stalls. A step that ends in a fault counts as a step.
Known and open: a contract that challenges its own claim again and again
keeps it from being rejected (it never becomes final either).

### Linux mode

`internal/rv/linux.go` lets the machine run an ordinary Linux program: a
statically linked ELF file for 64-bit RISC-V. There is no kernel in the
machine. The machine answers the system calls itself, which keeps it small
and leaves nothing a node could answer differently:

| A program asks for | The machine gives |
|---|---|
| Input and output | Standard input is the input of the run; standard output is its output; standard error is kept apart |
| Files | Whoever runs the machine decides what is behind them. A node puts the app's stored data there, so a file lives on the chain. A program works on its own copy until it closes the file or exits |
| Memory | Addresses handed out upward from a fixed base |
| Threads | Each thread has its own registers; they take turns after a fixed number of steps, or when one sleeps |
| Waiting and waking (futex, poll, event file) | Kept by the machine; no real time involved |
| The clock | One nanosecond a step; when every thread sleeps it jumps to the first alarm |
| Random bytes | The same bytes in every run: not for secrets |
| Network, anything else | "not there", the same answer on every node |

Linux mode adds to the instruction set what compiled programs use: the
short (compressed) instructions, atomics, and floating point with one
canonical NaN and the default rounding only. The hash of a machine in Linux
mode covers the float registers, every thread and the clock.

`internal/cgi` makes such a program an app of a node: one run for every
request, in the form of CGI (RFC 3875), with the app's stored values as the
program's files. An ordinary `net/http` handler in Go is an app without a
line about serv in it. The run of a write is part of applying the log, so
every node that replays the log runs it again and reaches the same data.

Known limits of files: a program works on its own copy of a file, so two
open copies of one file do not see each other and the last one closed
wins; a folder cannot be listed; a file is at most 1 MiB. A request may
take 50 million steps, and bytes moved by system calls count as steps. A
read-only request still holds the node's lock while it runs.

Not there yet: the judge on the chain does not know Linux mode (a result of
a Linux program cannot be disputed), a program that stays running between
requests, the network for programs, the
official RISC-V tests, a claim bound to an app's log (today the two sides
are given the same program by hand), who may be a node for which app, and
payment.

## From here to the goal

| Wanted | How it maps to serv | State |
|---|---|---|
| Static site | The files go into the log as blobs; a node serves them over HTTP | done |
| Dynamic site | An app answers HTTP requests | done, without headers and cookies |
| Deploy like a compose file | One file names the app, its code and its site; `serv up` writes it to the chain | done: `serv.yaml` with several apps. Services of other kinds (SQL, containers) cannot be named in it yet |
| Database (SQL) | SQLite inside the state machine | planned |
| Any container, any Linux software | serv's own RISC-V machine answers Linux system calls itself, so an unchanged program runs the same on every node. Slower than a normal server | started: a statically linked program with threads and files is an app of a node, one run a request (`examples/guestbook-linux`). Not yet: a program that stays running, network, a whole container image, disputes on the chain |
| A cluster nobody owns | Node operators register and are paid on the chain; a client finds nodes through the chain and checks their answers against state roots | planned, large |

## Limits, said plainly

- **Every write is a transaction.** Gas and one block of waiting (about 0.2 to 2 seconds on a layer 2, 12 seconds on Ethereum). The 2 MB example app took 46 transactions to deploy. A busy write path does not fit.
- **Everything in the log is public** until encryption before writing exists.
- **Code must be deterministic.** An app sees a fixed clock and fixed random numbers; it cannot call the network. Ordinary containers are not deterministic, which is why they need the Linux virtual machine above.
- **Someone must run nodes.** Until the operator network exists, that is you, on any computer. That computer is replaceable; it is not yet "nobody's".
- **A reader trusts the node it asks** until state roots are checked on the chain.
- **An app can loop forever**: there is no metering yet, so only deploy code you trust.
- **The HTTP API of a node has no sign-in.** It listens on a local address.
- **Signatures are the chain's own (secp256k1), not post-quantum.** That waits on the chains.

# Design

## Goal

No conventional server. Everything people run on servers today (containers and clusters of them, a compose file, dynamic sites, static sites, databases, caches, queues, object storage) runs with a blockchain as its home. EVM chains first.

"No server" means: nobody rents, patches or guards a machine that holds the app. It cannot mean "no computer": an EVM chain only runs EVM bytecode, and it is far too small and costly for a database or a web app (24 KB of code per contract, gas for every step and every stored byte, no network access). Something else must do the computing. In Serv that something is a **node**: any computer that runs the `serv` program. A node is disposable, because it keeps nothing the chain cannot give back.

## The idea: the chain is the log

Think of a recipe book nobody can change, and cooks. Any cook who follows the same recipes gets the same dish. Lose a cook, and a new one reads the book.

- The **chain** is the book. It keeps one ordered list of writes (the log) per app: "store X", "push job Y", "here is the app's code", "request Z for the app".
- A **node** is a cook. It reads the log from the start and computes the state of every service and of the app. Two nodes that read the same log hold the same state, byte for byte.
- The app's code is in the log too. A new node needs only the chain's address to run the app, and for a private one a key its owner named.

An entry holds at most 48 KiB of code, so code goes to the log in parts and a last entry, the commit, makes it the app. Each part names the SHA-256 of the whole code and where in it the part goes; the part at 0 begins a deploy and drops the parts an earlier one left. A part or a commit that does not follow the deploy begun last is refused and changes nothing. So of two deploys at once the one that began last is the app, whole, and the other fails at its next entry. This costs 34 to 37 bytes a part, and up to 4 for the size in the commit. A blob above 48 KiB goes to the log by the same mechanism: see "Large blobs".

| Part | Where | What it does |
|---|---|---|
| Log | On the chain (`contracts/ServLog.sol`) | Orders the writes. Stores one hash and one counter per app; the data is in events. Only accounts the owner allowed may write |
| Seal | In every node (`internal/seal`) | Seals what a private app writes before it goes to the chain, and opens it before it is applied |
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

## What works today

The one list of what runs on Serv, and what does not yet, is
[compatibility.md](compatibility.md). Everything in it is checked on a
local EVM chain only: no public test network, no more than two nodes, no
load.

## One layer on top of an EVM chain

The goal is an app with no machine that someone owns and an attacker can
take. Every app, small or large, runs on Serv; Serv is a second layer on an
EVM chain. Nothing of an app runs inside the EVM itself: its nodes only run
small contracts within tight limits, which is too little for a database, a
container or a long computation, and one way to deploy is simpler than two.

| Who | Does what |
|---|---|
| Serv nodes | Anyone may be one, with a stake. They run the app in a deterministic machine, serve its pages, and post the hash of its state to the chain |
| The EVM chain | Keeps the log, holds the rent and the stakes, and judges: a node that posts a wrong hash is proven wrong on the chain, one machine step at a time, and loses its stake |

A node is not a server beside the chain. It holds no authority: the chain
settles every dispute, and any node can be replaced by another that replays
the log. Today you run the nodes of your apps, or name the ones that may run
them, on any computer, and the chain too, since Serv is checked on a local chain only. A network of
operators who run nodes for others, with stakes, is planned (see "From here to
the goal"): until it exists an app is only as available as the
nodes you run or name.

The hardest part is that unchanged Linux software must
give the same result on every node. A probe on 2026-12-17 showed it can:
ordinary Ubuntu RISC-V programs, run twice in a deterministic RISC-V
machine, ended in the same hash of the whole machine, with the clock and
the random source fixed by the machine. That probe used an existing
emulator; it is not part of Serv.

Serv's own machine has started in `internal/rv`: a RISC-V computer (RV64IM,
and `fence.i`) written from scratch. Each step reads its instruction from
memory, so a program that changes its own code runs the new code at once. It has no clock, no random source and no devices. Its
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

Checked on a local chain: two whole programs and 3,814 single instructions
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
| Files | Whoever runs the machine decides what is behind them. A node puts the app's stored data there, so a file lives on the chain. What a program writes is kept there when it closes the file, ends, or has answered a request; who opens the file before that sees it too |
| Memory | Addresses handed out upward from a fixed base |
| Threads | Each thread has its own registers; they take turns after a fixed number of steps, or when one sleeps |
| Processes | Each has its own memory, files and signals; their threads take turns in one order. Memory is shared after `fork` until one writes to it. When the first process ends, all end |
| Signals | Only those that processes send each other, and the one that tells that a child ended. They are taken when a thread gets its turn; a call that has an answer by then gives it first. A fault (a bad address, a bad instruction) ends the process and calls no handler |
| Waiting and waking (futex, poll, event file) | Kept by the machine; no real time involved |
| The clock | One nanosecond a step; when every thread sleeps it jumps to the first alarm |
| Random bytes | The same bytes in every run: not for secrets |
| Network | The services of the app at their usual ports (below), and a name server that knows no names |
| Anything else | "not there", the same answer on every node |

Linux mode adds to the instruction set what compiled programs use: the
short (compressed) instructions, atomics, and floating point with one
canonical NaN, all five roundings and the exception flags. Floating point is
worked out in whole numbers, and the exception flags come from what a rounding
cut off: the flags of the node's own processor are never read and its rounding
is never set, so they cannot differ. Only a square root starts from the one the
processor gives, which IEEE 754 fixes to the last digit, and is then checked in
whole numbers. The hash of a machine in Linux
mode covers the float registers, the flags and the rounding mode of each
thread, every thread, every process with what it has open, and the clock.

`internal/cgi` makes such a program an app of a node: one run for every
request, in the form of CGI (RFC 3875), with the app's stored values as the
program's files. An ordinary `net/http` handler in Go is an app without a
line about Serv in it. The run of a write is part of applying the log, so
every node that replays the log runs it again and reaches the same data.

A program that listens on a TCP port is a server (`internal/rv/net.go`,
`internal/cgi/server.go`). It is started when its code becomes the app,
without a request, and runs until every thread sleeps while it listens:
there the machine halts and is kept. A request is handed to a copy of the
machine as one connection that already holds the request in HTTP; the
copy runs until the program has closed the connection and sleeps again.
For a request in the log the copy then takes the place of the machine and
its hash is stored in the state, so nodes whose programs differ in memory
differ in their state root. A server holds 128 MiB at most, and every page
it holds is charged to the request as steps. A request works on a copy of the
machine: memory is shared until one of the two writes to it, and the hash of
a page that did not change is not made again. The answer is read by
rules of Serv's own, not by a library: whether an answer is accepted
decides whether a request counts, so every node must decide the same. For a question, and for a request
that fails or takes too long, the copy is thrown away. The wall clock of
the program is the time of the request; between requests no time passes.
There is no network behind the sockets: nothing is random, and nothing
depends on when a node runs the request.

The services of an app stand behind ports of the program's own computer:
Redis at 6379, Postgres at 5432, Serv's HTTP API at 7378. `internal/wire`
speaks the first two, for a program inside and for a client of a node
alike. Nothing listens there but the machine itself: it answers while the
program sends, from the data as the request sees it, so every node gives
the same answer and what was written is kept or dropped with the request.
The commands of Redis run in the state machine, not in front of it: an
entry of the log holds the commands as they were said, so two clients that
count at the same time count twice, and a transaction is one entry.
A connection that stays open between requests is a part of the machine:
what is remembered of it (prepared statements, an open transaction) is
copied, hashed and counted as memory. A transaction is a copy of the
database: `COMMIT` puts it in place, or fails with 40001 when the database
changed since.

A client outside the app reaches a Postgres the app brought itself through
the node, and no connection of it stays open in the machine: that would be
state with a client on one node only, and a request ends when nothing has
anything left to do. The node speaks with the client, and makes one entry of
what the client says until it waits for an answer: its greeting, the message
and the end, with the name of the container the database is in, so that every
node means the same one. Every node delivers that to port 5432 as a whole
connection, as it delivers a request over HTTP to the front, and keeps what
it changed when the answer is whole. The greeting alone, and a message that executes nothing,
is a question: it is answered from a copy, and is no entry. The price is that
a session has no memory; the node only says prepared statements again.

A container image is read where the app is deployed, not by the nodes: its
layers become one package, and what it says about its start becomes the
file `.serv/start` in it (lines `arg`, `env` and `folder`, and `migrate` for
the migration step the owner names). So the nodes
have one form of an app to agree on. When a program starts another in its
place, the process gets new memory and keeps its number, its folder and
the files and connections that are not marked to be closed.

No time is kept with a file. The time a program is told is made of the
content, so that a program that looks whether a file changed, as Python
does for its compiled modules, sees that it did. The node does not pass
`Last-Modified` on to browsers for that reason.

A file above 64 KiB is kept in blocks of that size, each a stored value of
its own. A program that changes 8 KiB of a large file pays for a block or
two: to copy, to hash and to keep. Blocks that are all zero take no room.

A volume is a folder that outlives the containers. What the package has for
it becomes stored files when the app starts with that volume for the first
time; after that the package is not looked at for it. So an update cannot
mix the files of a new image into those of a running database.

A database in a compose file is started once where the app is deployed, as
its image says. What it makes in its volumes goes into the package, so every
node begins with the same files and does not repeat the work, which takes
billions of steps. Then it is ended with the signal its image names.
Containers that need it start when it listens and everything in the
machine sleeps.

Memory that processes share (`MAP_SHARED`, `shmget`) is in one range of
addresses, 512 MiB, the same in every process: there is one set of pages for
the machine, and a futex in it wakes threads of all processes. A local
socket has the name of a file instead of a port; the name goes with the
socket and is not kept.

Known limits of files: a folder is there only while a file is in it, or
until the app is deployed again; a file a program
writes is at most 256 MiB, and one request keeps at most 64 MiB; memory asked for
at a high address (`MAP_FIXED`) uses up the addresses below it. A request may take 500 million steps, and bytes moved by system calls count as steps. What files and
pipes hold outside the memory of the program takes room as memory does. A
read-only request is answered from a picture of the app and holds up no write.

Known limits of processes: at most 64, with 1024 threads together, 512 numbers
each and 256 locks on a file; a sleep that a signal ends does not tell the time
that was left, and `wait4` tells no use of time or memory.

Not there yet: the judge on the chain does not know Linux mode (a result of
a Linux program cannot be disputed), connections out of a program to another computer, a
claim bound to an app's log (today the two sides are given the same program by
hand), who may be a node for which app, and payment.

### WebAssembly apps

Since v0.22.0 an app of WebAssembly counts its own work. Every node
rewrites the code when it compiles it (`internal/wasm/meter.go`). The log
keeps the bytes the owner sent, and the rewrite follows from those bytes and
the version of Serv alone, so the count is the same on every processor and
with any version of wazero.

| What | How |
|---|---|
| A step | 64 plain instructions, about 10 ns; division, floats, calls and the like weigh more (`BenchmarkPrice`). The code is cut into regions that run to their end once entered, and a region is charged in full when it begins |
| The limit | 500 million steps a request, for an entry and a question alike, as for a Linux program. At the limit the call fails with "the app did not finish in 500000000 steps", on every node in the same region, and writes nothing. A migration step has 5,000 million |
| A call | Gets an instance of its own. What the instance starts with costs what it costs a Linux program: a page of 64 KiB 2048 steps, data and table entries a step for every 16 bytes. Then `_initialize` and `serv_call` run, or `serv_migrate` for a migration step |
| Host calls and SQL | 50 steps a call and a step for every 16 bytes it moves; a look at a stored value 300 more; a write 1200 more and a step for every 4 bytes; a listing of keys 300 more, and 50 for every key it passes and every write the call made before; a push to a queue two writes, and a pop a look and, when it takes a message, two writes; a blob a write and a step for every 4 bytes more for its hash; a statement of SQL what it costs a Linux program. The numbers are in `internal/state/price.go` |
| The services | An app reaches its stored values, their keys by prefix (`kv_list`), the cache (`cache_get`, `cache_set`), its queues (`queue_push`, `queue_pop`), its blobs (`blob_get`, `blob_put`) and its SQL database. They are those its node keeps for it: what the app writes is what an entry of the log for the service writes, at the time of the request. A call that is refused, such as one with a key too long, fails the request with the reason; it is paid for like the others, and nothing the request wrote is kept. What an app gives the cache, a queue or the blobs is at most 48 KiB, as in an entry of the log, and a stored value 1 MiB. A message that does not fit into the app's buffer stays in the queue |
| A list of keys | In the order of their bytes, at most 1000 a call and at most what the app's buffer holds. The last key is where the next call goes on, in the same request or in another |
| Depth | Each function has a frame weight, an upper bound of the stack a call of it takes in wazero's compiler: 8 bytes for each value it may spill, and 16 more for each of its first 64 values. A value takes a slot only when it is loaded again after it lost its register, so the values counted are the result of each instruction, what a call loads again, and where paths meet each variable written inside a block, once a block, with the parameters and results of its type. The calls that run may weigh 32 MiB, below the 50,000,000 bytes to which wazero grows a stack; one more fails with "the app calls deeper than it may". A Go app decodes JSON nested more than 300 levels deep and recurses more than 20,000 deep |
| NaN | Where the bits of a float can be seen (a store, a reinterpret, the sign of copysign), a NaN is 0x7ff8000000000000, or 0x7fc00000 as f32 |
| WASI | Serv's own: no arguments, environment or files. The wall clock is the time of the request; the clock of the call counts a nanosecond a step and moves to the alarm of a sleep; random bytes come from the request. Output is dropped. Anything else answers "not open" or "not there". Each function costs a call, random bytes a step for every 16 more |
| The compile | Some parts of wazero's compile grow faster than the code: it joins values where paths meet, walks up its tree of dominators from each block, way in and lookup of a variable, looks through the ways into a block, and follows values live through loops. Every pass of the compile of a function was read (wazero v1.12.0). The rewrite counts these parts from the code, as upper bounds, each weighted by its CPU time, and refuses code of more than 2^30 units and 256 for each of its bytes, before it compiles, on every node alike. Go apps make about 160 units a byte. What the limit lets in compiles in at most 3 seconds and 1 more for each MB of code, of CPU time on an M2: a test compiles the largest module of each kind the limit lets in, and random ones |
| Compiled code | A node keeps the compiled code of at most 64 apps and 256 MiB of WebAssembly, of the code that ran last. The code of each app is in a wazero runtime of its own, which goes when the code is forgotten: wazero keeps the function types of a runtime until it closes, and a module declares at most 1,024 types of at most 128 values |
| Refused, with the reason | SIMD, threads, tail calls, exceptions, a start function, more than one memory, imports other than functions, code above 32 MiB, code that would take too long to compile |
| The check before a deploy | `serv up`, `serv deploy` and a node's deploy do what a node does before the first call: the rewrite, the compile and an instance whose code does not run (`wasm.Check`). What fails there is refused before anything is written: the reason is the one a call would give |
| Processors | amd64 with SSE4.1, and arm64. Elsewhere wazero has only an interpreter, which stops calls at a depth of its own, and its compiled code for amd64 uses SSE4.1 |

## A deploy without a node

What an image and a registry do elsewhere, the log of an app does here. So
little was missing:

| An image and its registry | In Serv | Was it missing |
|---|---|---|
| The image is kept where everybody finds it | The code is in the log of the app, on the chain | no |
| It is named by its hash | Each part and the commit name the SHA-256 of the whole code, and every node checks it | no |
| Only its owner replaces it | The log contract takes entries of the accounts the owner allowed, and no others | no |
| It is pushed with one command | Only a node could write it: `serv up`, `serv node`, `serv dev` | yes: `serv deploy -chain` |
| A manifest says what it is and how it starts | A package says how it starts, in the file `.serv/start`. A module and a bare program say nothing that a person can read | in part: `serv manifest` |
| Anybody can compare what they have with what runs | Only a node knew the hash of the code it runs | yes: `serv verify` |

No contract was added or changed for this, and no entry of the log: a list of
images on the chain would say a second time what the log says, cost gas, and
could differ from it. Nodes of versions before and after agree on every log.

**The deploy.** It spends money, so it never happens without `-chain`: `serv deploy`
alone gives the code to a running node. `serv deploy -chain` is a node that ends when the code is
there. It makes no log contract, since each run would pay for another one and
for the whole app in it: it refuses a chain without one. It reads the log, and writes with the same calls as `serv up` (`putApp`
in `cmd/serv/main.go`, `Node.Deploy`). So the check of the code, the owner, the
readers, the confirmations and going on after a deploy that broke off are the
same ones. First it waits until all that its account sent before has a block.
When it ends without knowing what became of a transaction, it says so, and the
same command finds out and writes only what is missing.

**The manifest** is made from the code and says nothing that is not in it. So
it is not in the log, nobody has to sign it, and the same code has the same
manifest, byte for byte, on every computer. It is text, a line for each thing,
in this order:

| Line | How often | What |
|---|---|---|
| `serv-manifest 1` | once, first | The form. A line that is added or changes its meaning makes the next one; a Serv that does not know a form refuses it. Code with a migration step has `serv-manifest 2`, and all other code form 1 |
| `hash` | once | SHA-256 of the code, as it is in the log: 64 lower-case hex digits |
| `size` | once | Bytes of the code |
| `kind` | once | `webassembly`, or `linux` for a program or a package of them |
| `memory` | once | The most bytes of memory the app may hold: of a module what its memory may grow to, at most 128 MiB; of a Linux program 128 MiB, for each container up to four |
| `service` | once for each, in the order of the alphabet | Only `webassembly`: a service the module imports a function of (`blob`, `cache`, `kv`, `queue`, `sql`). What a Linux program uses, it says when it runs: every service is at its port |
| `container` | once for each container, when there are several | Only `linux`, as all that follow but `migrate`: the name of the container the lines after it are about. Requests from outside go to the first |
| `after`, `ready` | any number | A container that has to end well, or to listen, before this one starts |
| `front` | at most once | The port requests from outside go to; without it, the port the program listens on |
| `arg` | at least once | The program, and then each of its arguments, whole: a password in one is printed |
| `migrate` | any number, in form 2 only | `linux`: the program of the migration step, and then each of its arguments, whole. `webassembly`, after the services: `serv_migrate`, once, the export that is the step |
| `env` | any number | The name of a variable that is set. Its value is not printed. The hash covers it all the same: who can make the rest of the package can test a guess of it. So the manifest of a private app is for those who may read the app |
| `folder` | once for each container | Where the program is started; empty is the top |

The lines from `container` on are those of the file `.serv/start` of a package,
which has the values of the variables too; a line end inside one is `\n` and a
backslash `\\`. That file is the part of the description that nodes obey. It has
no number: every node has to read it in the same way for good, and refuses a
package whose file has a line it does not know. A later form begins with a line
that nodes of today do not know.

**The check.** `serv verify` reads the log from the chain, checks it against
the head in the contract as a node does, and compares the hash of the code
with that of the file. It runs none of the app, since which code is the app
follows from the parts and commits alone, unless code in the log has a
migration step (see "A safe update"). An archive of an image is made a
package first; that gives the same bytes with the same version of Serv, built
with the same Go. A manifest is compared whole, with the one made of the code
on the chain: a line that is unknown, missing or different is refused. What the
check cannot tell: whether a certain node really runs that code, what the code
does, or anything about the site, the data and the readers. And it is as good
as the nodes of the chain that are asked: the owner, the head and the entries of
one address come from that node alone, and hash to each other also when it made
up all of them. Several addresses must agree on the owner and the head at one
block, so one that answers right is enough. Without `confirmations` that is the
newest block, which a chain can take back. A private app is checked by those who can read it, since a hash in
the open would let everybody test a guess.

## Large blobs

A blob above 48 KiB goes over several entries, as the code of an app does, and
with the same code of the state machine (`internal/state/parts.go`). Each entry
is a part. It names the SHA-256 of the whole blob, the size of the whole, and
where in it the part goes.

| Question | Answer |
|---|---|
| When is the blob there | With the entry that holds its last part. The node puts the parts together and checks the hash of the whole. Before that a reader finds nothing. When the hash is another one there is no blob, and the parts are dropped. There is no commit after the last part: a blob does nothing when it comes, so one transaction less is paid |
| Who writes where | The code of an app has one place for its parts, since an app runs one code. For blobs each account that may write has a place of its own. So no account can add to, replace or end the upload of another, also when both write the same blob |
| What follows what | The part at 0 begins an upload, and drops what the same account left of an earlier one. Any other part has to go on where the last one of its account ended. Else it is refused and changes nothing |
| Parts that are never completed | They run out 86,400 seconds after the block of the last part, by the rule of "What runs out": nobody sees them from that second on, and an entry after it takes them out, the same one on every node. All parts of an upload count as one value there, and go in one piece |
| Trying again | The node waits until all that its account sent has a block, looks which parts are in the state, compares them with the data, and writes only the others. A blob that is there already is not written again. An upload that began goes on when the client goes away |

The limits, and why these:

| Limit | Number | Why |
|---|---|---|
| One blob | 16 MiB, 342 entries | The size of the largest object of the S3 API. When every entry waits for a block of Ethereum (12 seconds), that is more than an hour |
| Parts that wait | One blob for each account that may write, so at most 16 MiB for each | The owner of the app decides who may write. There is no limit for all accounts together: with one, some accounts could fill it and keep the others out. And it would save a node nothing: the same bytes, at the same price, can be kept for good as small blobs |
| Time parts are kept | A day after the last one | Long enough for a person to see that an upload stopped. Each part begins the day anew, so a slow chain does not matter |
| Memory to put a blob together | 32 MiB: the parts and the whole. A node that has the log to read does it for one blob at a time | Follows from the 16 MiB. A question that is answered meanwhile from an older picture of the state keeps the parts until it ends |

A node writes one large blob after the other, since a second one of its account
would drop the parts of the first. Two nodes that write with one account do
disturb each other: the upload that began first ends with an error (409).

Two ways that were there stay as they are. A file of a site, and an object of the
S3 API, is a list of blobs of at most 48 KiB. Each of these is whole by
itself, so an upload that stopped goes on, and equal pieces of two files are
kept and paid for once. As one large blob they would lose the second, and
every site that is on a chain would be paid for again. So `serv up` and
`serv deploy` put files of any size a site may have on the chain as before.

What an app keeps while it answers a request is a part of that request, and in
no entry of its own. A Linux program keeps a blob of up to 523,776 bytes with
`POST /_serv/blob`, and reads one of that size: it is what one answer on a
connection inside the machine holds. An app of WebAssembly keeps 48 KiB at a
time, as before: more would be another meaning of a call that is there. It can
read larger ones that came from outside.

### What a blob costs

**Measured: 42,369,120 gas for 1 MiB of random bytes**, in 22 transactions. The
test `TestTheGasOfABlob` keeps it through a node on a local chain and prints the
gas the chain counted; CI runs it in the job `chain`, in the step "The gas of a
blob of 1 MiB". The tables below are calculated, and show where the gas goes.

1 MiB is 22 transactions: 21 parts of 49,152 bytes and one of 16,384. The
calculation takes the dearest data, without a byte of zero, of a public app:

| Part | Gas | Rule |
|---|---|---|
| 22 transactions | 462,000 | 21,000 each |
| The data as calldata | 41,943,040 | 1,048,576 bytes, 40 each: the least a transaction with much data pays since EIP-7623 (Ethereum has it since the upgrade Prague). A byte of zero is 10 |
| What is around the data | 90,110 | 3,608 bytes of the calls, most of them zero |
| **Together** | **42,495,150** | about 40.5 gas a byte |

Under that rule the log and the work of the contract add nothing: a transaction
pays the larger of two sums, and the other one is smaller. That other sum is
what a chain without EIP-7623 takes:

| Part | Gas | Rule |
|---|---|---|
| 22 transactions | 462,000 | 21,000 each |
| The data as calldata | 16,777,216 | 1,048,576 bytes, 16 each (EIP-2028); a byte of zero is 4 |
| The data in the event | 8,388,608 | 8 a byte |
| The rest | about 1,600,000 | An estimate: the SHA-256 and the memory of the contract, its storage, the topics, and what is around the data |
| **Together** | **about 27,200,000** | |

The cost grows with the size: 16 MiB takes 16 times as much. Data with zeros
costs less. An entry of a private app is at most 6.25% and 49 bytes larger, and
costs that much more.

To get a price, ask the chain for its price of gas (`eth_gasPrice`, or
`cast gas-price`), and multiply: gas × price in gwei ÷ 1,000,000,000 is the cost
in the coin of the chain. At 1 gwei the 42.5 million gas above are 0.0425 of the
coin; that is arithmetic, not the price of any chain. Some layer 2 chains take a
fee for data beside the gas, which is not in it: look it up for the chain.

## What runs out

A value of the cache, and every name a client of Redis gives a time to live
(strings, hashes, sets, sorted sets, lists), has the second at which it runs
out in it. So have the parts of a large blob that is not whole yet. Two rules hold for every log from its first entry:

- **From that second on nobody sees it.** Every read compares that second with
  the time it reads at: for an entry the time of its block, for a question the
  clock of the node, or the time of the newest entry when that is later. So no
  answer depends on whether the value was taken out of the state already.
- **The entries after it take it out.** An entry that was carried out then
  takes out what ran out by the time of its block, what ran out first before
  the rest: 256 values at most, and as many more as the entry itself added that
  will run out. The rest waits for the next entries. An entry that is refused or
  fails takes out nothing, as it changes nothing else.

So what goes, and with which entry, follows from the log alone, never from the
clock of a node, from who reads, or from when a node started; the root, which
covers a value until it is taken out, is the same on every node after every
entry. What ran out goes faster than it comes, whatever an app writes, so a
cache does not grow with its age. The 256 are a small fixed amount of work and
are not charged; each further one stands for a value that the entry paid to
write. When no entry comes, nothing is taken out: a log that stands still keeps
what it has.

A list counts as one value, however long it is: its messages are beside each
other in the tree of the state, and are cut off in one piece. A list that ran
out and is filled again before its turn came begins as a new one. A list that is
emptied leaves the state with its last message.

The messages of a list have positions. A new list begins at the number of its
entry in the log times 2^32, on every node alike, and not at 0: so one that was
deleted, was emptied or ran out and is filled again is at another place, and
`WATCH` sees it, also when it looks the same. Two lists of one name that one entry
makes begin at the same place. From outside nobody sees the first of them; a
program that makes, watches and fills a list again within one request does not
learn of it. The number of an entry comes again after 2^32 entries, and a list
that is pushed to at the front goes below its place: neither mixes two lists,
since nothing of the old one is left when a new one begins.

To find what ran out, a machine keeps the values that do in the order of their
seconds. That order is made from the values, so it is not in the root, and it
changes with them in one step: what a request or a transaction that fails wrote
never reaches it. What it holds for a value, its key and 72 bytes, counts
towards the 64 MiB a request may write.

There is no switch for this in the log. A node built before it keeps what ran
out, so its root is another from the first value on that runs out, and so are
the steps of what looks through all stored values (`KEYS`, a folder that is
listed). A command on one string that ran out, such as `GET`, takes steps for its
bytes while it is stored and none for them once it is taken out, so a node built
before counts other steps there too. And it keeps a short record of a list that
was emptied, and begins every list at 0. Build all nodes of an app from a version
that has it.

## A safe update

**The trial.** A commit of code in the log makes it the app, whether it starts
or not, and every node has to do the same with a log that exists. So the log
is not where code is refused: the node that deploys tries it before it writes
anything (`Node.Try`, `Machine.Try`). A picture of the state costs nothing to
make. The code becomes the app of that picture by the same steps as on a
commit, on the block time the node reads now, and is asked for a path when the
owner names one. Then the picture is dropped. A trial takes one of the turns
of the node for questions, so requests to read go on beside it. It writes no
entry and changes no hash, and nodes of versions before and after agree on
every log. What it cannot tell is what others write between it and the commit.

**The rollback.** A machine keeps the code that was the app before the one
that is, one version, so each app takes up to 128 MiB more of a node's memory.
It is made from the log like the rest of the state, but is not in the root:
the root of a log that exists stays what it was. To bring that code back, a
text of 77 bytes is deployed as code is, in one part and a commit:

```
serv-back 1
<SHA-256 of the code before, 64 lower-case hex digits>
```

A commit of exactly this text makes the code before the app and starts it, and
the code that was the app is the one before from then on. A hash that is not
that of the code before changes nothing, on every node. So there is no new
kind of entry; what is new is the meaning of a commit of this text, which no
check of code ever let through. The data is not touched: a state from before
cannot come back without taking away what visitors wrote since.

**The migration step.** It is a part of the code: lines `migrate` in the file
`.serv/start` of a package, the program and its arguments. At the commit every
node runs it first, as it starts a server: with the files of the package, the
data and the services of the app, at the time of the block. What it writes
waits apart from the state. When it ends with the code 0 within 5,000 million
steps, that is taken in and the code becomes the app; else the commit changes
nothing but that the parts of the code are dropped: who deploys it again
writes and pays for all of them again. A rollback runs no step.
So the meaning of a commit is new for packages with this line, which every
version before refuses to run: on such a node the code becomes the app without
its step, and each request fails with the reason that the file has a line it
does not know. No other log changes its meaning.

**Older nodes.** All nodes of an app have to be of a version that knows both
before the first rollback or the first step. An older one takes the text of a
rollback, or a package with a step, for the code of the app, which it cannot
run. Each request to the app fails there with that reason, and changes
nothing, while the newer nodes apply it. An entry of an unknown kind would be
worse: it does nothing, and the older node would go on with other code at
once, without a word. But the failing ends with the next commit of ordinary
code. From then on the older node runs the same code as the others and answers
again, from a state that lacks every request in between and what the step
changed, and says nothing of it: the head of its log is right, and the root
of the state is compared with nobody's. Replaced by a newer version, it reads
the log from the first entry and agrees again.

Which code is the app no longer follows from the parts and commits alone when
a step may have failed. So `serv verify` looks for a step while it reads the
log, and when it finds one reads the log once more and runs the app, which
takes as long as the start of a node.

**The step of a module.** An app of WebAssembly has a step when it exports
`serv_migrate`, a function without parameters and results
(`internal/wasm/migrate.go`). So the code says it, and the log needs no new
entry. At the commit every node looks for the name among the exports, and when
it is there calls it in an instance of its own, `_initialize` first, with the
same counter and prices as a request and 5,000 million steps. Code without
the name is not even compiled then, and its hash, its prices and its state are
what they were. The step has every host call. `request` and `headers` give
nothing, `sender` is all zero, and `now` is the time of the block, from which
its random bytes follow too. What it gives `respond` is dropped, unless it
fails: then it is the reason in the error, which is how the SDKs tell the error
of a step. It fails when it traps, exits or runs out of steps, and when the
module cannot run at all. Something else under that name is refused by the
rewrite, so the check before a deploy finds it, and on the log it is a step
that failed. An older node does not know the name: it runs such a module
without its step and says nothing, so it has to be replaced first.

## Private apps

Each app has a data key of 256 bits. An entry is sealed with it before it
goes to the chain (XChaCha20-Poly1305, random 192-bit nonces), bound to the
app, the number of the key and the account that sends it: nobody can send a
copied entry again as their own. It is filled up in size first. The state
machine does not change, and the head of the log is over the sealed bytes,
so anybody can still check the order.

Each write costs more gas, since more bytes go to the chain. A sealed entry
is at least 305 bytes: the data filled up to 256, and 49 for the number of
the key, the nonce, the length and the tag. Above 256 bytes it is at most
6.25% and 49 bytes larger than the data. So an entry of a private app holds
49 bytes less than one of a public app (65,487). Who may read is an entry
too: 1,309 bytes for one reader, and 1,200 more for each further one, written
again when a reader is taken off.

The first entry of a private log gives the data key to its readers, sealed
for each with HPKE (ML-KEM-768 and X25519 together): what is on a chain can
be copied today and attacked when there are quantum computers. Only the
owner of the app in the contract can write such an entry. When a reader is
taken off, the next one brings a new data key, with the one before it sealed
inside: who is named later walks back from the newest key and reads the
whole log. An entry sealed with an older key does nothing, and who wrote it
at that very moment writes it again. The reader that was taken off can open
such an entry: for the few seconds until every node has read the new key, it
can still see what is written.

All nodes must agree on which entries do nothing. One that nobody who may
write sealed is such an entry, for every reader alike. One that this node
has no key for is not: the node stops there, and does not go on with another
state than the others. Each data key has a check value in the open, so that
an owner cannot give two readers different keys unseen.

`/_serv/status` tells the root of the state. Of a private app it tells a
keyed hash of it, since a guess of a small state could be checked with the
root itself.

A node never takes silence for "public": it writes in the open only when the
first entry of the log was, or who runs it says so. It reads no entry that
the head of the log in the contract does not count, reads them again when
the block it read that head at left the chain meanwhile, and writes nothing
until
what it applied hashed to that head once: a log that is not the chain's is
refused before anything is written. A node whose log does not hash to the
head stops serving the app (`503`, and `"diverged": true` in
`/_serv/status`) and writes nothing; started anew, it replays the log.

The rent decides whom a node serves, never what the state is: it is in no
entry and no hash. A node that nobody paid for 30 days after it stopped the
app lets go of the state, the keys and the compiled code, and applies no
entry. When the rent is paid it reads the log from the first entry and
checks it against the head as a new node does; until then it serves nothing
of the app.

Who owns an app, the head of its log and its rent come from the node of the chain
that serv asks. Messages and logs name such a node by scheme, host and port.
Given several (`rpc: a,b,c`, or `-rpc a,b,c`), all are asked
about one block: the newest that all of them hold, by its hash. They must
give the same answer; the block may be at most 8 blocks
(`evm.MaxBlocksApart`) below the newest one of them holds, and is never
older than a block asked about before. Else nothing is answered, and the
node waits. So an answer about another block, or another answer about the
same block, is refused as long as one of them answers right; the head a
node goes by may be up to 8 blocks old; and one of them that is behind, or
answers so, stops reads and writes until it catches up. With `confirmations`
set, with one address or several, the block is that many below the newest one
that all of them hold: owner, head, rent and entries are read there, and a write is
done when its block has as many on top. When the chain moves to another branch
before that, the write takes the entry of the block that has it then. A node also says in
its log when the chain counts fewer entries than it did before. **With one
address, the node takes its answer**: use a node of the chain that is yours or that you trust. A node
that runs already checks one more thing: every new data key must hold the
one before it. Not yet: checking the owner and the head with proofs of
storage against a block header the node checks itself, so that one node of
the chain is enough.

The reading key is made by Serv, apart from the key of the account: that one
is secp256k1, which a quantum computer gets from a signature. Neither key is
in the environment of a program Serv starts (a build command, docker), or in
an app it deploys. The file of the reading key is not hidden from programs
of the same user of the computer: they can read it, as any file of that user.

Every writer of a private app runs Serv v0.21.0 or later. An older node knows
nothing of sealing: it writes what its visitors send in the open, to the
chain for good, and the other nodes leave those entries out. Before an
account runs an older version, its owner takes it off as a writer in the
contract. A node that is newer sees it: when an account sends an entry that is
not sealed to a private app, the node leaves the entry out as before, and once
it has read the log to its end logs one warning for that account, which says
when it is to be taken off as a writer. The entry stays in the log for good, so
a node that starts anew reads it again; it asks the contract then, and says
nothing of an account that is no writer any more. It remembers at most 64
accounts, and says once when it stops saying.

Anybody can create an app of any name, name your reading key and let your
account write to it. What you then write is sealed for the readers that
account names. So `serv up` and `serv node` write only into an app of their
own account, or of the account that `owner:` in the file or `-owner` names,
and stop otherwise before they write anything. A node of somebody else
names that account with `-owner`, and says that the app is not of its own.
`serv host` makes the same check for each line of its list, which names the
app and, when it is not of the host's account, the account it belongs to
(`shop 0x...`). An app that fails the check is not served, and is tried
again as any app that does not start; the other apps of the list go on,
since one wrong line must not stop the apps of other people. A line that
names another owner than before starts the app anew.

## From here to the goal

| Wanted | How it maps to Serv | State |
|---|---|---|
| Static site | The files go into the log as blobs; a node serves them over HTTP | done |
| Dynamic site | An app answers HTTP requests | done, with a short list of request headers and the app's own answer headers |
| Deploy like a compose file | One file names the app, its code and its site; `serv up` writes it to the chain | done: `serv.yaml` with several apps, and a `docker-compose.yml` whose services become one app. `serv deploy -chain` does it for an app of `serv.yaml` without serving it |
| Database (SQL) | SQLite inside the state machine | done, also for Postgres drivers |
| Any container, any Linux software | Serv's own RISC-V machine answers Linux system calls itself, so an unchanged program runs the same on every node. Slower than a normal server | works, in part: programs, servers and container images, with several processes; what exactly is in `docs/compatibility.md`. Not yet: a network, disputes on the chain |
| A cluster nobody owns | Node operators register and are paid on the chain; a client finds nodes through the chain and checks their answers against state roots | planned, large |

## Limits, said plainly

- **Every write is a transaction.** Gas and one block of waiting (about 0.2 to 2 seconds on a layer 2, 12 seconds on Ethereum). The 2 MB example app took 46 transactions to deploy. A busy write path does not fit. A node waits at most five minutes until a block has a transaction; then the write ends with an error that names the transaction and says that it may still count, and the next write is sent. A deploy that broke off goes on after its last part when the same code is given again; the node waits first until all that its account sent has a block.
- **A node that runs an app reads all of it.** On the chain an app is sealed, see "Private apps"; that it exists, when it writes, and about how much, is seen.
- **Code must be deterministic.** An app sees the time of its request, a clock that counts its steps and random numbers drawn from the request; it cannot call the network. Ordinary containers are not deterministic, which is why they need the Linux virtual machine above.
- **Someone must run nodes.** Until the operator network exists, that is you, on any computer. That computer is replaceable; it is not yet "nobody's".
- **A reader trusts the node it asks** until state roots are checked on the chain.
- **A node that runs WebAssembly apps is amd64 with SSE4.1, or arm64.** Elsewhere wazero has no compiler, and its interpreter stops calls at another depth. Linux programs run on any processor.
- **Apps in one node share that computer.** When it has no memory left the node ends, with all its apps. And apps at names of one domain (`shop.example.com`, `blog.example.com`) can set cookies for each other in a browser, as any two sites there can: give apps that do not trust each other domains of their own.
- **The services of an app have no sign-in.** They listen on a local address of their own, apart from the one visitors use.
- **Signatures are the chain's own (secp256k1), not post-quantum.** That waits on the chains.

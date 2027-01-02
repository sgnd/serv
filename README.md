# Serv

Run apps and what they need (database, cache, queue, object storage) with a blockchain as their home instead of a server you keep alive. EVM chains first.

Serv keeps one ordered log of writes per app on the chain, the app's code included. A node, any computer running `serv`, replays the log into the state of the app and its services. A node keeps nothing the chain cannot give back, so any node replaces any other. [The design, the goal and the limits](docs/design.md).

**Checked on a local EVM chain only.** Do not put anything of value on it yet.

What runs on Serv today, and what does not yet: [docs/compatibility.md](docs/compatibility.md).

## Try it

Needs Go 1.27.5 or newer. Serv has no release yet; build it from the newest code on main:

```sh
git clone https://github.com/sgnd/serv
cd serv
go install ./cmd/serv
```

CI builds and tests it on Linux (amd64 and arm64). The examples below run from this checkout.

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
| `migrate` | A program and its arguments that change the data for new code, once at each deploy (see "An update"). For a container image, or code that is a Linux program; an app of WebAssembly has the step in its code |
| `check` | A path of the app, such as `/health`, that new code has to answer before it becomes the app (see "An update"). Absent: it only has to start |
| `chain` | `rpc` and `contract` of an EVM chain; `confirmations` and `from_block` when it is not a local one (see "On an EVM chain"). Absent: a chain held in memory, lost on exit |
| `chains` | More chains, each under a name of yours, with the same keys as `chain`; for `serv deploy -chain <name>` (see "Deploy without a node") |

`serv up` checks the code of every app before it writes anything, as every node does before the first call: it rewrites a module so that it counts its steps, compiles it and makes an instance of it, without running any of its code. A module that fails there (one with SIMD, say, one whose types are wrong, one that imports what no node has, or one above a limit, such as code that would take too long to compile) is refused with the reason, and nothing goes to the chain. A Linux program or a package is loaded as Serv's machine loads it when the app starts, and none of it runs: a program for another processor, or one whose loader is not among its files, is refused with the reason too. `serv deploy` checks the same way.

What only the chain or your computer can tell is asked before the first transaction too, for every app of the file: whether the addresses it listens on are free, whether each address under `rpc` answers, whom each app belongs to, whether its rent can be read, and whether there is a reading key. So a mistake in the second app is found before the first is paid for, and before a new log contract is.

Run `serv up` again after a change: only files and code that changed are written.

### An update

New code is tried before it is written. The node that deploys starts it on a copy of the data the app has at that moment, and throws the copy away. When the code does not start, or does not answer a `GET` for the path under `check` with a status from 200 to 399, the deploy ends with the reason: nothing of the code was written or paid for, and the code before goes on. A changed list of `readers` is written before that, and stays.

```yaml
apps:
  shop:
    code: shop.wasm
    check: /health    # in a compose file under x-serv; serv deploy -check /health to a running node, which has to know it
```

- A server has to come to listen. A program that is started for every request, and ends with an error when there is none, has to answer `GET /` with any status. A module of WebAssembly is not started before its first request: name a `check` for it.
- The path is asked of the code, not of the site.
- The trial is about the data at that moment. What others write between the trial and the last entry of the deploy it cannot know.
- An app that does not exist yet is tried without data, before it is created. With several apps in one file, one that comes first may be written before a later one that exists already is tried.

When new code wants the data in another shape, give the app a migration step: a program of the app that runs to its end before the new code starts, with the files, the variables and the services the app has.

```yaml
apps:
  notes:
    code: image.tar
    migrate: [python, manage.py, migrate]    # a program of the image; for a Linux program [/app, migrate]
```

- Code and data change together or not at all. When the step ends with an error, or takes more than 5,000 million steps (ten times what a request may, about a hundred seconds), nothing it did is kept, and the code before goes on.
- It is tried on the copy of the data first, so a step that fails there costs nothing. One that passes the trial and still fails on the chain, because the data changed in between, costs the whole code: its parts are dropped, and the next deploy writes and pays for all of them again.
- It runs once at each deploy, also when the same code is deployed again, so it has to find out what is done already, as migration tools do. Every node runs it, also one that reads the log later.
- What it writes may be 64 MiB, the SQL database aside.
- A compose file has no such step: there, let the services wait for one that ends (`depends_on` with `service_completed_successfully`), which runs at every deploy within the steps of a start.

An app of WebAssembly has its step in its code, so `serv.yaml` says nothing of it. In Go (`examples/notes`):

```go
//go:wasmexport serv_migrate
func migrate() { serv.Migrate(step) }

func step() error {
	_, err := serv.Exec("CREATE TABLE IF NOT EXISTS notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL, at INTEGER NOT NULL)")
	return err
}
```

In Rust it is `serv::migrate!(step);` beside `serv::app!`, with a `step` that gives a `Result`. All of the above holds for it too, and:

- It has what a request has: stored values, the SQL database, the cache, queues and blobs. There is no request and no visitor: the request is empty, the sender is all zero, and the time is that of the block.
- An error it gives is told to who deploys. A panic fails the step as well, but its text is not kept.
- `serv up`, `serv deploy` and `serv manifest` refuse a module that exports `serv_migrate` as anything but a function without parameters and results.

To go back to the code that ran before, without writing it again:

```sh
SERV_KEY=<private key> serv rollback -rpc <url> -contract 0x... -app shop               # which code, and what it costs; writes nothing
SERV_KEY=<private key> serv rollback -rpc <url> -contract 0x... -app shop -to <hash>    # does it
```

It costs two small entries in the log, whatever the size of the code: the log is never cut, and the newer code stays in it. Each node keeps one version, the one before; run it again with the hash of the newer code and that one is back. What to know before:

- **Only the code goes back.** What the newer code wrote stays as it is: stored values, files, the database. So does the site. When the newer code changed the shape of the data, the older one has to cope with it: it is tried on a copy of the data first, with `-check` for a path it has to answer, and refused when it does not start.
- What the program held in memory is lost, as at every deploy.
- `serv up` with the newer code in its file deploys that again: put the older code there too.
- What a migration step changed stays changed, and the step of the older code does not run again.

**Replace every older node first.** All nodes of an app have to run a Serv that knows `serv rollback` and `migrate` before either is used for the first time. An older one takes the rollback, or a package with a step, for code it cannot run:

- Until the next deploy, every request to the app fails there, with the reason in its log.
- From the next ordinary deploy on it answers again, and says nothing: but from data that is not that of the other nodes. The requests that failed there are missing, and what the step changed.
- A module of WebAssembly with a step is worse there: an older node runs the code at once, without the step, and says nothing.
- Started anew with a newer Serv, it reads the log from its first entry and agrees with the others.

Two deploys of one app at the same time do not mix their code: the deploy that began last becomes the app, and the other stops at its next write and says that another deploy began after it. A deploy that broke off half way changes nothing for the next one.

### A compose file

`serv up` also takes an ordinary `docker-compose.yml`, unchanged. All its services become one app: each is a container with its own files and ports, they reach each other by name. `postgres` is the official image, or one you built from it, run as it is; `redis` is the one Serv has itself.

```sh
cd examples/compose
go run ../../cmd/serv up
```

Docker builds the images for `linux/riscv64`, and is not needed after that. The example takes about a minute and a half to start, and then answers at http://127.0.0.1:7378. A part of its own in the file says where the app lives; without it the chain is in memory:

```yaml
x-serv:
  rpc: https://...          # of an EVM chain; several, separated by commas, must agree
  contract: "0x..."         # the log contract; absent: a new one
  confirmations: 3          # blocks on top of a block before it counts; absent: none
  from_block: 1234567       # the block of the log contract; absent: all blocks are searched
  front: web                # the service requests from outside go to, when several have ports
  readers: [node.pub]       # who else can read the app; see "Who can read an app"
  owner: "0x..."            # the account the app belongs to, when it is not yours
  check: /health            # a path the app has to answer before an update; see "An update"
  # public: true            # instead of readers: everybody can read it, the images and all variables too
```

What of a compose file works is in [`docs/compatibility.md`](docs/compatibility.md).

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

The first run puts the log contract on the chain and prints its address and its block; write the address into `contract`. `rpc` may name several nodes of the chain, separated by commas (`rpc: https://a...,https://b...`): the node reads and writes through the first. Who owns the app and the head of its log are asked of all of them about one block, the newest that all of them hold, by its hash. All must give the same answer; that block may be at most 8 blocks below the newest one of them holds, and is never older than a block asked about before. Else nothing is answered and the node waits. So the head a node goes by may be up to 8 blocks old, and one address in the list that is behind, or answers so, stops reads and writes until it catches up.

Two more keys are for a chain that is not on your own computer. `serv node` and `serv host` take them as `-confirmations` and `-from-block`, a compose file under `x-serv`:

| Key | What |
|---|---|
| `confirmations` | How many blocks have to be on top of a block before what is in it counts. A chain can take back its newest blocks; one that takes back no more than this many takes back nothing your node applied. 0, the default, is right for a local chain. Every write waits for them, and a deploy is many writes, one after the other: choose the smallest number your chain needs. A node of the chain that is no archive answers about the last 128 blocks or so, and refuses a larger number. Do not set it on a chain that makes a block only when somebody writes, such as `anvil` as it starts: the wait would end in an error after five minutes |
| `from_block` | The block the log contract was put in, which Serv prints with its address. Blocks before it are not searched for entries. One that the chain has not reached, or that is newer than the first entry of the app, is refused when Serv starts |

What a client sees of a write that waits for confirmations:

| Who writes | What happens |
|---|---|
| Every client | The answer comes when the write counts: with `confirmations: 3` and a block every 12 seconds after about 50 seconds. Serv has no time limit for that, but clients have: many of Redis give up after a few seconds, so set their limit above that time, and turn off that they send a command again by themselves. A write that a client gave up on counts all the same |
| `serv deploy` to a node | It waits until the whole deploy is on the chain, which for 2 MB of code is about 46 writes: with the numbers above some 40 minutes. End it, and the node goes on with the deploy. Give the same code again to the same running node, and you get the outcome of that deploy |
| `serv up`, `serv deploy -chain` | The same wait. End it, and the deploy stops |

A deploy that stopped, because `serv up`, `serv deploy -chain` or the node ended or the chain stood still, goes on where it stopped when you give the same code again: Serv waits first for what your account sent before, and no part that is there is paid for again.

One case is left to you. When you ended `serv deploy` to a node, the node finished the deploy, and the node was started anew since, it does not know that you were not told. It takes the same code for a deploy on purpose: all of it is written and paid for again, and the program starts anew. So look in the log of the node first: it says `code deployed`, with the hash, when a deploy is done. `serv up`, and `serv deploy -chain`, write nothing when the code is the app already.

A write ends with an error when no block takes it for five minutes, or when the chain stands still that long before the confirmations are there. The error says that the write may still count (over HTTP status 504, for Postgres code 08007): look for what it does before you send it again. Writes that waited in line behind one that no block took end with it. They were not sent, and their error does not say that they may count.

Services that sell access to a chain limit how many blocks one question for logs may span. Serv asks for all blocks at first, and when that is refused, for 10,000 at once and fewer until the service answers. Set `from_block` there: without it a node that starts searches the whole chain in such parts.

A second node on another computer, with its own account, needs the address of the log contract and the account the app belongs to:

```sh
SERV_KEY=<another key> go run ./cmd/serv node -rpc http://127.0.0.1:8545 -contract <address> -app guestbook -owner <account of the first node> -addr 127.0.0.1:7379
```

When the owner named its reading key (see below), it replays the log and serves the same site and the same answers. It cannot write until the owner allows its account in the contract.

### Deploy without a node

`serv up` stays and serves the app. `serv deploy -chain` only writes it to the chain and ends: for a computer that builds, while others run the nodes. It needs no node of yours, only a node of the chain (`rpc`):

```sh
SERV_KEY=<private key> serv deploy -chain default              # the app of serv.yaml, to the chain under chain
SERV_KEY=<private key> serv deploy -chain test -app shop       # to the one named test under chains
SERV_KEY=<private key> serv deploy -chain default shop.wasm    # this file in place of the one under code
```

```yaml
chain:                       # where serv up runs; -chain default
  rpc: https://...
  contract: "0x..."
chains:                      # others, for -chain and their name
  test:
    rpc: http://127.0.0.1:8545
    contract: "0x..."
apps:
  shop:
    code: shop.wasm
```

It does what `serv up` does before it serves: it builds the app, checks the code, the site, the readers and the addresses in the file, and only then writes: it creates the app when there is none, names its readers, and writes the code and the site, of each only what changed. An app of another account is refused unless `owner:` names that account. When it ends early, run it again: it waits for what was sent, and goes on where it stopped. A compose file is brought up by `serv up` only.

It never puts a new log contract on the chain, and refuses a chain without `contract`. When you have none yet, start `serv up` or `serv node` once without one: it makes the contract and prints its address and its block, for `contract` and `from_block`.

Without `-chain`, `serv deploy app.wasm` gives the code to a running node, also in a folder whose `serv.yaml` names a chain: the one at 127.0.0.1:7377, where `serv dev` listens, or the one `-node` names.

### Check what an app runs

Whoever knows the address of the log contract and the name of an app can check that it runs the code they have, without the key of an account:

```sh
serv verify -rpc https://a...,https://b... -contract 0x... -app shop shop.wasm      # or image.tar
serv manifest shop.wasm > shop.manifest                                              # what the code is, in a few lines
serv verify -rpc https://a...,https://b... -contract 0x... -app shop shop.manifest  # the same check, without the code
```

`serv verify` reads the log from the chain and compares the hash of the code. It ends with an error when the app runs other code. A public app can be checked by everybody; a private one by its owner and its readers, with their reading key.

What the answer holds for:

- It is as good as the nodes of the chain that are asked. With one address, that node alone says who owns the app and what its log is, and one that makes up both is believed. With several, all must agree, so one that answers right is enough.
- It names the account the app belongs to. Compare it with the one you expect.
- It is about the code. It does not check the site, the data or the readers.
- It runs nothing of the app, unless code in the log has a migration step: then it runs all of it, to know whether the step worked, and takes as long as a node that starts.
- It says what is in the log of the app, not which node keeps to it.
- It goes by the newest block, which a chain can take back. `-confirmations` has it go by an older one.

A manifest has the hash of the code, its kind, the memory and services it may use, and how it starts: every argument, whole, and of variables the names only. Give the manifest of a private app only to those who may read the app: who can make the rest of the package can test a guess of a value, such as a short password, against the hash. The same code has the same manifest. For an app with `files:`, `serv manifest -app shop` in the folder of `serv.yaml` makes it of the package that goes to the chain; it runs the `build` of the app first, as `serv up` does. Each line is described in "A deploy without a node" in [`docs/design.md`](docs/design.md).

### Many apps in one node

Put the apps that are on the chain in a file, one on a line, and one node serves them all, each at its own name. A line holds the name of the app, and after it the account the app belongs to when that is not the account of the node (the address of the node's own account there says the same as none):

```sh
printf 'shop\nblog 0x...\n' > apps.txt
serv host -rpc <url> -contract 0x... -apps apps.txt
curl http://shop.localhost:7378/
```

Add a line and that app starts; take one out and it stops; change the account on a line and the app starts anew. An app of another account than its line says is not served, and the node says what to write; the other apps go on. An app that is asked much leaves turns for those that are asked little. While the chain does not answer, reading goes on and writing waits. `go test -v -run TestTwentyApps ./internal/cgi` measures what twenty apps take on your computer.

### Who can read an app

What an app writes to the chain is sealed: its code, its files, the variables, and every request with its cookies. Only the owner and the readers the owner names can open it. The first `serv up` on a chain makes a reading key on your computer and says in which file it is. **Keep a copy of that file**: without it, and without a node that can still read the app, its data is lost for good.

A node of somebody else can run the app only when you name it. They print their public key with `serv key`, and you put it in `serv.yaml` (in a compose file under `x-serv`):

```yaml
apps:
  shop:
    readers: [node-of-a-friend.pub]   # files with what serv key printed, or the text itself
```

Take a reader out, run `serv up` again, and Serv prints who is taken off: it reads nothing that is written once your other nodes know, a few seconds later. What it read before, it has read. And a node that runs an app sees what the app sees: name only those you trust with the data.

An app that everybody may read and check says `public: true` (`serv node -public`). An app is private from its first entry on or never.

`serv up`, `serv node` and `serv host` write only into an app of your account. Anybody can create a name first, name your reading key and let your account write: what you write would be sealed for their readers. When you do mean to write into an app of another account, or to run a node of it, say so under the app (in a compose file under `x-serv`), with `serv node -owner 0x...`, or on the line of the app in the list of `serv host` (`shop 0x...`):

```yaml
apps:
  shop:
    owner: "0x..."   # the account the app belongs to
```

Each node that writes to a private app runs a build of Serv that knows private apps: an older one writes in the open. A private app costs more gas per write: see "Private apps" in [`docs/design.md`](docs/design.md).

### The services by hand

Visitors reach the app and its site, and `/_serv/status`. The services are at an address of their own, on this computer only: whoever reaches it reads and changes everything, as with the port of a database. `serv dev` listens there at 127.0.0.1:7377; `serv node` and `serv up` do when `-services` or `services:` names it.

```sh
curl -X PUT -d 'hello' http://127.0.0.1:7377/_serv/kv/greeting
curl http://127.0.0.1:7377/_serv/kv/greeting

curl -X PUT -d 'token' 'http://127.0.0.1:7377/_serv/cache/session?ttl=60'
curl -X POST -d 'job 1' http://127.0.0.1:7377/_serv/queue/jobs
curl -X POST http://127.0.0.1:7377/_serv/queue/jobs/pop

curl -X POST -d 'file content' http://127.0.0.1:7377/_serv/blob    # prints the address
curl http://127.0.0.1:7377/_serv/status                            # entries applied, log head, state root

curl -X PUT -d 'meow' http://127.0.0.1:7377/_serv/s3/photos/cat.txt   # object cat.txt in bucket photos
```

A cached value is gone after its `ttl`, in seconds, and the writes that follow take it out of the state, so a cache does not grow with its age.

The S3 API is at `/_serv/s3` of the same address, in path style: `/_serv/s3/<bucket>/<key>`. Signatures are not checked. What of it works, and what the `aws` command was tried with, is in [`docs/compatibility.md`](docs/compatibility.md).

### Writing an app

An app is a WebAssembly module. In Go it uses [the SDK](sdk/go/serv/serv.go): a `GET` is a question the node answers from its state; every other method is written to the chain first, then run by every node. See [the guestbook](examples/guestbook/main.go), and [files](examples/files/main.go) for the services: `serv.Keys` lists the stored keys that start with a prefix, `serv.CacheGet` and `serv.CacheSet` keep values that run out, `serv.QueuePush` and `serv.QueuePop` are a queue, and `serv.BlobPut` and `serv.BlobGet` keep data under its hash. They are the services of the section above: what an app keeps there is read by hand too, and the other way round.

In Rust it uses [the SDK for Rust](sdk/rust/serv/src/lib.rs), which has the same calls under the names of Rust (`serv::cache_get`, `serv::queue_push`) and no dependency. [The guestbook in Rust](examples/guestbook-rust/src/lib.rs) does what the one in Go does:

```sh
rustup target add wasm32-wasip1    # once
cd examples/guestbook-rust
go run ../../cmd/serv up
```

An app of your own is a library of the crate type `cdylib` that has the folder `sdk/rust/serv` as a path dependency, as [its `Cargo.toml`](examples/guestbook-rust/Cargo.toml) shows. CI builds the SDK and this example with the Rust that [`rust-toolchain.toml`](rust-toolchain.toml) names, compares the answers of the two guestbooks and tries every call of the SDK (`scripts/rust.sh path/to/serv`, on Linux, with `anvil` running). There is no SDK for TypeScript.

A request may take 500 million steps, the same count as for a Linux program, though a step is not the same work in both. A step of WebAssembly is 64 plain instructions, about 10 ns, so a request has about five seconds; a host call, SQL and random bytes cost steps too. The migration step of an app may take 5,000 million (see "An update"). An app that runs longer, or calls deeper than it may, fails on every node at the same point and changes nothing. The time an app reads is that of its request, its random bytes come from the request, and a NaN it stores is always the same one, so every node gets the same result. How it is counted: "WebAssembly apps" in [`docs/design.md`](docs/design.md).

## SQL

Every app on a node has a SQL database (SQLite). A write is an entry of the
log, so every node ends with the same database file, byte for byte.

```sh
curl -d '{"sql":"CREATE TABLE note (id INTEGER PRIMARY KEY, text TEXT)"}' localhost:7377/_serv/sql
curl -d '{"sql":"INSERT INTO note (text) VALUES (?)","args":["hello"]}'    localhost:7377/_serv/sql
curl -d '{"sql":"SELECT * FROM note"}'                                      localhost:7377/_serv/sql/query
```

SQL whose result would differ between nodes is refused: `random()`, `uuid()`, the date
and time functions (use `now()`, the time of the block), `PRAGMA`, `ATTACH`.
The work of a statement is counted, also what a function does with a long
text, and has a limit (about 400,000 rows written by one statement); one that
needs more fails, the same on every node. An app's own code uses the
database too: `serv.Exec` and `serv.Query` of the SDK (`examples/notes`),
or over HTTP from a Linux program (below).

### What changed, for another system

A search index, a warehouse or a cache beside the app can follow its SQL database. Start the node with `-sql-changes` (`serv dev`, `serv node`), or write it in `serv.yaml`, and ask at the address of the services:

```yaml
apps:
  shop:
    services: 127.0.0.1:7377
    sql_changes: true
```

```sh
curl 'localhost:7377/_serv/sql/changes?after=1'
```

```json
{"entries":[{"number":2,"time":1798884000,"rows":[{"table":"note","change":"insert","row":1}]}],"last":3}
```

Each entry of the log that changed the database is there once, with its number, the time of its block, and the rows in the order in which they changed: `insert`, `update` or `delete`. `row` is the rowid, which is the `INTEGER PRIMARY KEY` when the table has one; in a table `WITHOUT ROWID` it is the list of the values of its primary key, a blob as base64. `was` is there when an update changed `row`, with the one before. What is in the row is not told: read it with `/_serv/sql/query`, and take a row that is not there any more as deleted.

To follow:

1. Ask, and keep `last`. It is the newest entry the node read, whatever that changed.
2. Read the tables whole with `/_serv/sql/query`, in parts when a table is large (`WHERE rowid > ? ORDER BY rowid LIMIT 1000`).
3. Ask with `?after=` and the number you kept, read the rows that are named, and keep the new `last`. Do it again every second or so.

A row that changed between 1 and 2 is named again in 3; reading it twice does no harm. Begin again at 1 when the answer has the status 410, or when it or one of its entries has `copy`, which says why the rows are not told: the node dropped them, the tables themselves were changed (`CREATE`, `ALTER`, `DROP`), or one request changed more than 1 MiB of them, about 10,000 rows. Status 503 says that the node has not read the log that far yet, as after a start: ask again later with the same number.

- The node keeps the newest 4 MiB in memory, and nothing of it is on the chain. After a start it reads the log again and has the same changes with the same numbers.
- A request that failed tells nothing, and neither does what a transaction took back, a question, or the trial of new code. What a migration step writes is told with the entry of its deploy.
- The node carries out each write to the database a second time to see its rows, so writes, and the start of a node, take longer. That is why it is off without the option. Nodes agree whether they have it or not.
- Only who reaches the address of the services can ask; visitors cannot, and `serv host` and compose files do not have it.
- A Postgres the app brought itself is a program of the app with files of its own. Its changes are not told here, and a client from outside cannot follow its replication, since a connection to it lasts for one message.

## The machine and the court

Serv has its own computer: a RISC-V machine written from scratch in
`internal/rv`. It has no clock, no random source and no devices, so the
same program with the same input takes the same steps on every computer,
and the whole machine has one hash.

It runs ordinary Linux programs, unchanged. There is no Linux kernel
inside: the machine answers the program's system calls itself. Threads and processes take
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

An app can be an ordinary Linux program that knows nothing about Serv. The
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
A request may take 500 million steps. A step of the machine is one
instruction, and the bytes a system call moves count as steps too; 500
million of them take about ten to twenty seconds. A program that fails or
runs longer changes nothing. A request and its answer hold at most 1 MiB
each.

A program that listens on a port instead is a server: Serv starts it once, when it is deployed
(the files and SQL it writes then are kept once it listens), and it stays running, with what it keeps in memory
(`examples/counter-server`, plain `http.ListenAndServe`). Every request is
one connection to it.

A program can bring files along, as a program in a container image does:
the app is then a package, a tar archive with the program as the file
`app` at its top and beside it the files and folders it finds when it runs
(`examples/pages-server`: a template and a folder of pages). In
`serv.yaml`, `files:` names the folder and `serv up` packs it with the
code; an archive made with `tar` works the same. What the program writes is stored for
the app and lies over the files of the package: a file can be written
over, a folder lists both. A file a program writes holds at most 256 MiB, a
package at most 128 MiB, and 256 MiB when it is unpacked.

A container image is an app too, from an ordinary Dockerfile. That is how
an app in Python or JavaScript runs (`examples/python-notes`):

```dockerfile
FROM python:3.13-alpine
WORKDIR /srv
COPY app.py .
CMD ["python", "app.py"]
```

```yaml
apps:
  notes:
    listen: 127.0.0.1:7379
    build: [docker, build, --platform=linux/riscv64, "--output=type=docker,dest=image.tar", .]
    code: image.tar
```

`serv up` (or `serv deploy image.tar`) takes the archive that `docker
build` or `docker save` writes, puts its layers together and makes a
package of it, with its command, its environment and its folder. The
server in it listens on the port in `PORT`. What is in an image goes to
the chain, and to every node of the app. An app in Python is started once on your
computer first, at every `serv up`, about half a minute, to bring the modules Python compiles:
compiling them at every start takes longer than a start may.

A program can start another in its place (`exec` in a shell script, or
`CMD python app.py`), or one beside it.

A Linux program finds the services of its app where it finds them on any
server, with the client or the driver it already uses:

| Service | Address | Given to the program |
|---|---|---|
| Postgres | `127.0.0.1:5432`, also as `db`, `database`, `postgres`, `postgresql`, `pg` | `DATABASE_URL` |
| Redis | `127.0.0.1:6379`, also as `redis`, `cache`, `queue` | `REDIS_URL` |

The names are in `/etc/hosts`. A package that brings that file, or sets
one of the variables, keeps its own. `BEGIN`, `COMMIT`, `ROLLBACK` and
savepoints work here; when another connection wrote to the database in
between, `COMMIT` fails with the code 40001 and the program tries again.
What a connection did not commit is lost when the app is deployed again.

The SQL database is there over HTTP too, at the
address in `SERV_URL` (`http://127.0.0.1:7378`), with the same two calls a
client outside uses: `POST /_serv/sql` for a statement that writes,
`POST /_serv/sql/query` for one that reads, the body
`{"sql":"...","args":[...]}` (`examples/notes-server`). Nothing leaves the
machine for it: every node gives the same answer. What the statements of
one request write is kept together when the request is answered, and
dropped together when the program ends, does not answer in time, or the
request was only a question (a GET). An answer with an error status, such
as 500, is an answer: what was written before it is kept. A server can write while it starts too, so it can make its tables
then. An answer of the database to a
program holds at most half a MiB.

Not there yet for Linux programs: connections to anywhere else,
programs that are not statically linked, and vector instructions. Random
bytes a program asks for are the same in every run (every node must be able to
repeat it): a program must not make secrets from them. A system call the machine does not know answers "not
there". The machine is far slower than a real processor: see the time a
request may take, above.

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

Today the court judges bare machine code only (RV64IM). A Linux program
runs in the machine, but the contract that takes one step does not know
Linux mode yet, so its result cannot be disputed on the chain. All of this
is checked on a local chain only.

## Rent

An app is rented by the hour and paid for in advance, as a server is. The owner of the app pays (anyone may), in a token of the chain (a stablecoin); the people who use the app pay nothing and need no wallet. Amounts are in the smallest unit of the token. `-rate` and `-floor` are prices of one hour, and a payment buys whole hours: it costs the rate times the hours. `-months n` is a short way to write `-hours` with n × 720 hours (a month is 30 days).

```sh
serv rent deploy -rpc <url> -token 0x... -floor 1000 -rate 2500   # once: a rent contract
serv rent pay    -rpc <url> -rent 0x... -contract 0x... -app shop -hours 720   # 30 days; -months 1 is the same
serv rent status -rpc <url> -rent 0x... -contract 0x... -app shop
serv node -rpc <url> -contract 0x... -rent 0x... -app shop         # serves while the rent is paid, and 3 days more
```

`serv rent pay` first prints the account the app belongs to, so a wrong name shows before any money moves. It does not refuse: anyone may pay for any app. In `serv.yaml` the rent contract is `rent:` under `chain:`. The rate can never be set below the floor the contract was created with. What was paid is not paid back. `-contract` is the log contract the app lives in: the same name in another log is another app. What is not there yet is in [the list of what works](docs/compatibility.md).

What a node that asks rent does when the paid hours end:

| When | The app | `rent` in `/_serv/status` |
|---|---|---|
| 7, 3 and 1 days before | Goes on. The node warns in its log, once for each | `ending`, with `rent_warning_days` |
| For 3 days after the end | Goes on, in grace | `grace` |
| After the grace | Stopped: visitors get `402 Payment Required`. Whoever reaches the local addresses of the node (`-services`, `-redis`, `-postgres`) can still read the data and take it out; writes are refused | `stopped` |
| 30 days after it stopped | The node lets go of its copy, and says so in its log 7 days before. It does so only when the chain just told it that the rent is still not paid; until then the app stays `stopped` | `released` |

Paid before the copy is gone, the app is back within seconds. Paid later, the node reads the log from the chain again and serves the app when it is done; until then it answers `503`. Nothing is deleted on the chain. New hours start at the payment, or where the paid hours end when that is later.

`/_serv/status` also has the seconds (Unix time) `paid_until`, `served_until` and `kept_until`. The clock is that of the node, or the time of the newest entry of the app when the chain is ahead. An app that nobody ever paid for is not served, has no grace, and says `never_paid`. A node that is started anew says the newest line again, since it keeps nothing. `serv host` has no local addresses for the services: to take data out, run `serv node -services` for that app.

## Redis and Postgres clients

A node also answers clients of two popular protocols, on a local address only (no password is asked):

```sh
serv dev -redis 127.0.0.1:6379 -postgres 127.0.0.1:5432
redis-cli set greeting hello
psql "host=127.0.0.1 port=5432 sslmode=disable" -c "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)"
```

The Postgres protocol is in front of the SQL service, so the SQL is SQLite's, and for a client of a node there are no transactions over more than one statement (a program inside an app has them). A Postgres the app brought itself, as a container, is another thing: `-database 127.0.0.1:5433` (`database:` in `serv.yaml`, the port for 5432 in a compose file) lets clients reach that one. There the SQL is that of Postgres, every message is a paid entry of the log, and a transaction has to be one message.

What each one can and cannot do is in [the list of what works](docs/compatibility.md).

## Layout

| Path | What |
|---|---|
| `cmd/serv` | The command line |
| `internal/chain` | The seam to a chain, and the in-memory chain |
| `internal/evm` | The EVM chain: JSON-RPC, transactions, the contract's bytecode |
| `internal/state` | The deterministic state machine behind every service |
| `internal/wasm` | The runtime for apps |
| `internal/node` | A node: follows the log, serves reads, sends writes |
| `internal/wire` | The protocols of Redis and Postgres |
| `internal/image`, `internal/compose` | Container images and compose files, made into one package |
| `sdk/go/serv` | What an app written in Go imports |
| `sdk/rust/serv` | What an app written in Rust uses |
| `examples/guestbook` | A small app: static page, dynamic site, `serv.yaml` |
| `examples/guestbook-rust` | The same app in Rust |
| `examples/files` | A small app that keeps files with the services |
| `examples/compose` | Three containers in a `docker-compose.yml` |
| `contracts/` | The contracts (the log, the court, the rent) and their tests |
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

After a change to `contracts/ServLog.sol`, run `forge build` and copy the new bytecode into `internal/evm/servlog.hex`; `TestBytecodeMatchesTheBuild` fails until you do. The same holds for `contracts/ServRent.sol` and `internal/evm/servrent.hex`, and for the two contracts of the court, `ServStep.sol` and `ServCourt.sol`, in `internal/court`; there `TestEmbeddedCodeIsTheCurrentBuild` fails and prints the new bytecode.

CI runs the tests for every change on two kinds of processors, and on one of them the contracts, the tests on a chain, the race detector for the packages where it matters most, and the fuzz tests. The full run with the race detector belongs to a release. CI also compares the commands of Redis with a real one (Redis 8.10), walks the built command through the workflows above on a local chain, all but a compose file and the court (`scripts/walk.sh path/to/serv`, with `anvil` running; the script says why those two are left out), holds the size of the build and the start time of `serv version` to limits (`scripts/budgets.sh`), scans for secrets (`scripts/secret-scan.sh`: the new commits of a pull request, and on a push to `main` or a `v*` tag those since the last `v*` tag), and rehearses a release with a rollback to the one before. The two scripts run on Linux only. Mutation testing of the code that decides who may read or write (`.github/mutation-targets.txt`) is not in CI: run `scripts/mutation.sh` on your own computer; it waits for a gate that gives it room, and writes its results outside the repository. [AGENTS.md](AGENTS.md) has the rules of the code; [skills/serv/SKILL.md](skills/serv/SKILL.md) teaches an AI agent to use Serv (copy the folder to where your agent keeps its skills).

Some tests need something from outside, and are skipped without the variable that names it. CI has a job of its own, on one kind of processor, for each of these: the official RISC-V instruction tests on Serv's machine (`SERV_TEST_RISCV`, built by `scripts/riscv-tests.sh`), the official image of Postgres as the database of an app (`SERV_TEST_POSTGRES`), and images of Python and Node.js, each answering requests on two nodes that must come to the same state (`SERV_TEST_PYTHON`, `SERV_TEST_NODE`). The images are archives of `docker save` for `linux/riscv64`; the jobs `riscv`, `postgres` and `runtimes` in [ci.yml](.github/workflows/ci.yml) show how each is made.

## License

Serv is free and open source under the
[GNU Affero General Public License v3.0](LICENSE) (AGPL-3.0). You can use it
for any purpose, at home or at work. If you change Serv and give it to
others, or let them use it over a network, you must share the source code
of your version under the same license.

Want to build Serv into a closed-source product, or does your company
not allow AGPL software? A [commercial license](COMMERCIAL_LICENSE.md) is
available. Contributors sign a short
[Contributor License Agreement](CLA.md) in each pull request; see
[CONTRIBUTING.md](CONTRIBUTING.md).

© Sugeng Agung Suganda

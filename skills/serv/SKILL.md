---
name: serv
description: Run apps, databases, caches, queues and files on an EVM blockchain with serv. Use when a project has a docker-compose.yml, a Dockerfile, a Go, Python or Node.js web app or a static site that should run on serv, or when the user names serv, serv.yaml or serv up.
---

# serv

serv runs an app and its services from a log on an EVM chain. Any node can take the place of another.

## Before you start

- `serv version` tells whether it is there. From the source: `go build ./cmd/serv`.
- Look up what runs in [compatibility.md](https://github.com/sgnd/serv/blob/main/docs/compatibility.md) before you promise something. It is the one list.
- Without a chain in the file everything is in memory and gone when serv stops: use that to try things.

## Bring up a project

| The project has | Do |
|---|---|
| A `docker-compose.yml` | `serv up` in its folder. Docker builds the images for `linux/riscv64` |
| A Dockerfile | A `serv.yaml` with `listen`, `build` and `code: image.tar`, as in [python-notes](https://github.com/sgnd/serv/blob/main/examples/python-notes/serv.yaml) |
| A Go web server | A `serv.yaml` with `listen`, `build`, `build_env` and `code`, as in [counter-server](https://github.com/sgnd/serv/blob/main/examples/counter-server/serv.yaml) |
| An app to write in Rust | A library that uses the SDK for Rust, built for `wasm32-wasip1`. Copy [guestbook-rust](https://github.com/sgnd/serv/blob/main/examples/guestbook-rust/src/lib.rs) with its [Cargo.toml](https://github.com/sgnd/serv/blob/main/examples/guestbook-rust/Cargo.toml) and [settings](https://github.com/sgnd/serv/blob/main/examples/guestbook-rust/serv.yaml), and point the dependency at the folder `sdk/rust/serv` of a checkout of serv. An ordinary Rust web server was not tried |
| A static site | A `serv.yaml` with `listen`, and `site` with the folder |

Read what `serv up` prints: it names most parts of a compose file that do nothing on serv; the list in compatibility.md has the rest.

## On a chain

With an empty `contract` every `serv up` puts a new log contract on the chain, which costs money. Write the address it prints into the file after the first run, and the block it prints as `from_block: 1234567` in the same part.

On a chain that is not local, ask the user how many blocks it may take back and set `confirmations: 3` or what fits (`serv node -confirmations 3 -from-block 1234567` the same). Every write waits for that many blocks, and a deploy is many writes. Leave it out for a local chain such as `anvil`, which makes no block while nobody writes.

`rpc:` may name several nodes of the chain, separated by commas (`serv node -rpc https://a...,https://b...` the same): serv reads and writes through the first, and all of them must give the same owner and head of an app at one block, else the node waits. When the user does not run a node of the chain of their own, suggest two or three providers there.

An app on a chain is private: only its owner and the readers the owner names can read it. The first `serv up` makes a reading key on this computer and says in which file it is; tell the user to keep a copy of that file, since without it what the app holds can be lost for good. A node of somebody else runs the app only when it is named: they give what `serv key` prints, and it goes under `readers:`. `serv up`, `serv node` and `serv host` refuse an app that belongs to another account; `owner: "0x..."` under the app, `serv node -owner 0x...`, or the line `shop 0x...` in the list of `serv host` says that writing into it is meant. Every node that writes to a private app runs serv v0.21.0 or later.

To put an app on the chain from a computer that does not serve it, run `serv deploy -chain default` in the folder of `serv.yaml`: it writes what `serv up` would write, and ends. `serv deploy -chain test` takes the chain of that name under `chains:`, and `-app` names the app when the file has several. It spends money as `serv up` does, but makes no log contract: it refuses a chain without `contract`, which `serv up` makes and prints. When it ends early, run the same command again. Without `-chain`, `serv deploy app.wasm` gives the code to a running node.

## Update an app

New code is tried on a copy of the data first, by `serv up` and `serv deploy`: when it does not start, the old code goes on and the new code is not paid for. Give the app a path that shows it works, `check: /health` in the file (`serv deploy -check /health app.wasm` to a running node): the new code has to answer it with a status from 200 to 399. An app of WebAssembly needs one, since it is not started before a request. When a deploy says that the code was tried and is refused, the reason follows: mend the code, do not take the check out.

When new code wants the database or the files in another shape, name the program that changes them, `migrate: [python, manage.py, migrate]` in the file, for a container image or a Linux program (there `migrate: [/app, migrate]`). An app of WebAssembly has the step in its code instead: in Go a function exported as `serv_migrate` that calls `serv.Migrate(step)`, as in [notes](https://github.com/sgnd/serv/blob/main/examples/notes/main.go), in Rust the macro `migrate!(step);` of the SDK. Write a step so that it can run again: it runs at every deploy. It runs once at each deploy, before the new code starts, and may take ten times the steps of a request. When it fails nothing is changed. A rollback does not undo it. Like a rollback, it needs every node of the app to be new enough first: see below.

When new code turns out wrong, `serv rollback -rpc https://a... -contract 0x... -app shop` prints the hash of the code before and what it costs to bring it back, and writes nothing. Show the user both, and that only the code goes back: what the newer code wrote to the data stays. With `-to` and that hash it is done. Put the older code into the file too, or the next `serv up` deploys the newer one again. Before the first rollback or migration step, every node of the app has to run a serv that knows both; ask the user who runs the others. An older node runs a module of WebAssembly without its step, in silence; after a rollback or a package with a step it fails every request until the next deploy, and after that answers from data that is not that of the other nodes, without a word.

## Follow the SQL database from another system

Start the node with `-sql-changes`, or write `sql_changes: true` beside `services:` under the app in `serv.yaml`. `GET /_serv/sql/changes` at the address of the services then tells which rows each entry of the log changed. Keep `last` of an answer first, then read the tables whole with `/_serv/sql/query`, then ask with `?after=<last>` again and again and read each row that is named; one that is not there any more was deleted. On status 410, or when the answer or an entry has `copy`, begin again with a whole copy. On 503 ask again later with the same number. It makes each write to the database take about twice as long on that node, so turn it on only when something follows.

## Check and pay

To check that an app runs certain code, run `serv verify -rpc https://a...,https://b... -contract 0x... -app shop shop.wasm`. Name two or more nodes of the chain: the answer is as good as they are, and one alone could make it up. It is about the code, not the site or the readers. It names the owner of the app; have the user compare it. It needs no account and writes nothing; of a private app it needs a reading key that can read it. `serv manifest shop.wasm` prints what the code is and how it starts; that text can be given to `serv verify` in place of the code. It prints arguments whole, and its hash lets others test a guess of a variable: give the manifest of a private app only to those who may read the app.

When the nodes ask rent, `/_serv/status` says how far the end is: `rent` is `paid`, `ending` (with `rent_warning_days`), `grace`, `stopped`, `released` or `never_paid`, and `paid_until`, `served_until` and `kept_until` are Unix seconds. Tell the user at `ending`. At `stopped` the data can still be read at the local addresses of the node, until `kept_until`; writes are refused. Paying brings the app back at every stage.

## Ask the user first

- Before anything goes to a public chain, by `serv up`, `serv deploy -chain` or `serv rollback -to`. It costs money, and it stays there for good.
- Before a file says `public: true`: everybody can then read the app and all its variables, passwords too, for good.
- Before a file says `owner:`, `serv node` gets `-owner`, or a line in the list of `serv host` names an account, for an account that is not the user's: what is written then is sealed for the readers that account names.
- Before `serv rent pay`: it moves money that is not paid back.
- For the key of the account: the user sets `SERV_KEY` in their own shell. Never ask for its value, print it, or write it to a file.
- The same for the reading key: `SERV_READ_KEY`, or the file `serv/read.key` in the folder for settings. Only what `serv key` prints may be shown and shared.

## When it does not start

| It says | It means |
|---|---|
| does not listen on the port requests go to | The program ended or waits for something; its last output follows |
| the code was tried on a copy of the data and is refused | The new code does not start with the data of the app, or does not answer its `check:` path; the old code goes on. The reason follows |
| did not answer in N steps | One request did more work than is allowed |
| the image is for the processor "amd64", or an error of Docker for linux/riscv64 | That image does not exist for the processor of serv; look for an Alpine or Debian based one |

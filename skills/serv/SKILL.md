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
| A static site | A `serv.yaml` with `listen`, and `site` with the folder |

Read what `serv up` prints: it names most parts of a compose file that do nothing on serv; the list in compatibility.md has the rest.

## On a chain

With an empty `contract` every `serv up` puts a new log contract on the chain, which costs money. Write the address it prints into the file after the first run.

## Ask the user first

- Before anything goes to a public chain. It costs money, and it stays there for good.
- Before a file says `public: true`: everybody can then read the app and all its variables, passwords too, for good.
- For the key of the account: the user sets `SERV_KEY` in their own shell. Never ask for its value, print it, or write it to a file.

## When it does not start

| It says | It means |
|---|---|
| does not listen on the port requests go to | The program ended or waits for something; its last output follows |
| did not answer in N steps | One request did more work than is allowed |
| the image is for the processor "amd64", or an error of Docker for linux/riscv64 | That image does not exist for the processor of serv; look for an Alpine or Debian based one |

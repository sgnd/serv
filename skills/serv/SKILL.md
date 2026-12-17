---
name: serv
description: Run apps, databases, caches, queues and files on an EVM blockchain with serv. Use when a project has a docker-compose.yml, a Dockerfile, a Go, Python or Node.js web app or a static site that should run on serv, or when the user names serv, serv.yaml or serv up.
---

# serv

serv runs an app and its services from a log on an EVM chain. Any node can take the place of another.

## Before you start

- `serv version` tells whether it is there. From the source: `go build ./cmd/serv`.
- Look up what runs in `docs/compatibility.md` before you promise something. It is the one list.
- Without a chain in the file everything is in memory and gone when serv stops: use that to try things.

## Bring up a project

| The project has | Do |
|---|---|
| A `docker-compose.yml` | `serv up` in its folder. Docker builds the images for `linux/riscv64` |
| A Dockerfile | A `serv.yaml` with `build:` and `code: image.tar` (see the README, "container image") |
| A Go web server | A `serv.yaml` with `build:` for `GOOS=linux GOARCH=riscv64 CGO_ENABLED=0` |
| A static site | A `serv.yaml` with `site:` and the folder |

Read what `serv up` prints: it names each part of a compose file that does nothing on serv.

## Ask the user first

- Before anything goes to a public chain. It costs money, and it stays there for good.
- For the key of the account: the user sets `SERV_KEY` in their own shell. Never ask for its value, print it, or write it to a file.

## When it does not start

| It says | It means |
|---|---|
| does not listen on the port requests go to | The program ended or waits for something; its last output follows |
| did not answer in N steps | One request did more work than is allowed |
| no image for linux/riscv64 | That image does not exist for the processor of serv; look for an Alpine or Debian based one |

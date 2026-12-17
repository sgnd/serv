# What runs on serv

This is the one list of what serv supports. Other documents link here and
do not repeat it. A row says "works" only when a test in this repository
runs it; "not yet" means exactly that.

The aim: people move from an ordinary server without rewriting. So serv is
to speak what popular tools already speak (the S3 API, the Redis protocol,
the Postgres protocol, container images), not only an API of its own.

State: v0.16.0, checked on a local chain only.

## Apps

| What | State | Notes |
|---|---|---|
| Go program (`net/http`, standard library) | works | Built for Linux on RISC-V, statically linked. Either a server that listens on a port (`examples/counter-server`) or one run a request (CGI, `examples/guestbook-linux`) |
| Go program compiled to WebAssembly with the serv SDK | works | `examples/guestbook` |
| Rust, C, C++, Zig | not yet | Expected to need little, statically linked or with the C library of the image (musl was tried, with Python and Node.js; glibc not): not tried, no test |
| Python | works, in part | Tried: CPython 3.13 of the image `python:3.13-alpine` for `linux/riscv64`, unchanged, with a server of the standard library (`http.server`) that reads and writes SQL with `urllib` and writes a file. An image from an ordinary Dockerfile runs (`examples/python-notes`). The image of Python holds no compiled modules (`.pyc`), and compiling them takes more steps than a start may: where an app is deployed from an image, it is started once first and brings the modules that were compiled. A module it imports only later is compiled then, and kept among its files; after a deploy with other code it is compiled anew. With `PYTHONDONTWRITEBYTECODE` or `PYTHONPYCACHEPREFIX` set nothing is kept, and the app does not start in time. Not tried: packages of `pip`, frameworks (Flask, Django, FastAPI), modules in C from outside, `asyncio`, `subprocess` (there is one process) |
| Node.js | works, in part | Tried: Node.js 22 of Alpine 3.22 for `riscv64`, unchanged, with a server of `node:http` that reads and writes SQL and writes a file; with and without `--jitless`. It starts in about ten seconds and the first answers take about one: it is a large program. Not tried: packages of `npm`, frameworks (Express, Next.js), workers, `child_process` (there is one process) |
| PHP, Ruby, Java, .NET | not yet | Not tried. The machine runs programs that are linked when they start, so they may need little |
| A program that stays running (a server that listens on a TCP port) | works, in part | Started once, when it is deployed; what it keeps in memory stays from one request to the next and is the same on every node. A request reaches it as one HTTP connection. The program runs only while it answers: between requests it stands still, so a timer or a background worker moves only then. Its memory starts anew with every deploy and may be 128 MiB at most; a program has 500 million steps to start listening, and what it does after it first sleeps while listening waits for the first request. The wall clock is the time of the request, so it can step back a little between two requests of one block. The answer must be plain HTTP/1.0 (no `Transfer-Encoding`). Standard output holds 1 MiB over the life of the server. Not yet: `MSG_PEEK` on a socket, `select`, more than one connection at a time, WebSocket and other long connections, connections out to anything but the services of its own app |
| Container image (Dockerfile, OCI image) | works, in part | The archive of `docker build --output=type=docker`, `docker save` or the OCI layout, for `linux/riscv64`, layers plain or packed with gzip (not zstd), 1 GiB in all when unpacked. Taken from it: the files, `ENTRYPOINT` and `CMD` (as a list or as a text for the shell), `ENV`, `WORKDIR`. Not looked at: `USER`, `EXPOSE`, `VOLUME`, `HEALTHCHECK`, who owns a file and who may read it. An entrypoint that is a shell script works when it ends in `exec` and starts nothing before: there is one process, so no `$(command)`, no pipe between commands, no `&`. On a computer of another processor, `RUN` needs the emulation of Docker. An app can also be a package it made itself: a tar archive with the program as `app` and the files and folders it finds when it runs (`files:` in `serv.yaml`, or an archive of `tar` in the ustar, pax or GNU form, plain or packed with gzip; tried with the `tar` of macOS). The program is an ELF file, or a script whose first line names its interpreter. Links are followed. Not yet: other processors than RISC-V, making a link, renaming a folder, removing a file of the package (a file written over it can be removed or renamed, and the old one shows again), starting a second program beside the first. A folder is there only while a file is in it. One request may write 64 MiB of files; every save and every rename counts, and 4 KiB more for each, so it makes at most about 16,000 files. On a few points links differ from Linux: creating or renaming onto a link writes the file it leads to, and links that lead in a circle are told as a name that is too long. Opening a name that is not there costs one step for every item the app has stored and 25 for every file, once in a request |
| Outgoing network calls from an app | not yet | A Linux program can connect to the services of its own app at `127.0.0.1:7378` and nowhere else. A call to another computer needs a design: every node must see the same answer |

## Data services

| What | State | Notes |
|---|---|---|
| Files of a program | works | The files of its package, and over them what it writes, stored as the app's data on the chain. Up to 1 MiB a file. A folder can be listed; listing costs a step for every stored value of the app. A file of the package can be written over, not removed; an empty folder a program makes is not kept |
| Key-value | works | serv's own HTTP API and SDK |
| SQL: SQLite | works | Through serv's HTTP API. A Linux program uses the same API from inside its app, at the address in `SERV_URL` (`examples/notes-server`): what one request writes is kept together or not at all. A statement costs the request 200,000 steps and one more for every 16 bytes of the database; an answer to a program holds at most half a MiB. A WebAssembly app uses `serv.Exec` and `serv.Query` of the SDK (`examples/notes`). One request may ask 10 million steps of the SQL machine (about 200,000 rows written by one statement). A SQL statement of a WebAssembly app is not charged to the app yet. Nodes of one chain must be built with the same versions of Go and SQLite: which JSON is taken and the texts of SQL errors follow them. Not yet from inside: the Postgres protocol, cache, queue and blobs; key-value from a Linux program (its files are stored values) |
| PostgreSQL protocol | works, in part | A node started with `-postgres 127.0.0.1:5432` (in `serv.yaml`: `postgres:`), a local address only: no password is asked and TLS is refused. Tried with `psql` 17 and these drivers, each with inserts, queries, parameters and `RETURNING`: pgx 5.7 (all its modes, and `database/sql` over it), `psycopg` 3.2, `psycopg2` 2.9, `pg` 8 for Node.js. Statements, several in one query, parameters (`\bind`, the extended protocol), rows in parts, CSV. **The SQL is that of the SQL service (SQLite), not that of Postgres**: no `pg_catalog` (so `\d` fails), no Postgres types or functions. A statement that only reads is answered by the node; any other is one paid entry in the log, also when it then fails on a rule of the table. **No transactions over more than one statement**: `BEGIN` and `COMMIT` are accepted with a warning, every statement is committed as it runs, and `ROLLBACK` warns that what was written stays. Parameters and answers in text or binary form; in binary form a parameter is a whole number or a float (not `numeric`), a text, a boolean, a date or a time, not bytes or an array; a parameter the client names no kind for stays text; a date is stored as text and comes back so. **What a driver sends without a kind is stored as it writes it**: a boolean of pgx or `pg` as the text `t` or `true` (of `psycopg` as 1), bytes of pgx as the text `\x..`, and a number stays text unless the column has a number type: write `CAST($1 AS INTEGER)`, or send 1 and 0. A column of `REAL` whose rows are all whole numbers is told as `int8`. A write answers with at most 500,000 bytes of rows; `WITH .. INSERT` tells no count; a message of a client is at most 48 KiB, a larger one ends the connection; at most 8 portals of a connection hold rows not fetched yet; a column is told as `int8`, `float8` or `text` by the values in it; no `COPY`, `LISTEN`, cancel. Not tried with an ORM, nor with JDBC |
| PostgreSQL dialect (its SQL, types, catalogs) | not yet | |
| MySQL / MariaDB | not yet | |
| MongoDB | not yet | |
| Cache with expiry | works | serv's own HTTP API |
| Redis / Valkey protocol | works, in part | A node started with `-redis 127.0.0.1:6379` (in `serv.yaml`: `redis:`), a local address only: there are no passwords. Tried with `redis-cli` 8.10. Strings are the cache: `SET` (with `EX`, `PX`), `SETEX`, `GET`, `MGET`, `DEL`, `EXISTS`, `EXPIRE`, `TTL`. Lists are the queue, in at the end and out at the front: `RPUSH`, `LPOP`, `LLEN`. Every write is a paid entry in the log (a delete of nothing and a pop from an empty list write nothing); times to live count whole seconds of the chain's clock, so one may end a few seconds early or late. `EXPIRE` writes the whole value again and overwrites a `SET` that lands in between. A removed or run-out value still takes room in the state. Not yet: `INCR` and other counters, `SET NX`, hashes, sets, sorted sets, streams, publish and subscribe, transactions, scripts, scans, version 3 of the protocol |
| Queue | works | serv's own HTTP API |
| Kafka, RabbitMQ, NATS, SQS | not yet | |
| Object storage (blobs) | works | serv's own HTTP API |
| S3 API | works, in part | At `/_serv/s3` of a node (path style). Tried with the `aws` command (2.39): make a bucket, copy up and down, list, remove. Objects up to 16 MiB; the `aws` command sends a file above 8 MiB in parts unless its `multipart_threshold` is raised. Each 48 KiB of an object is one paid entry in the log; the same object put again writes nothing. A key has no part that is empty, `.` or `..`. Not yet: multipart uploads (larger files), copies, tags, versions, access keys and private objects, times of change (so `aws s3 sync` sends every file each time, and finds nothing to write for those that did not change) |

## Web and deploy

| What | State | Notes |
|---|---|---|
| Static site | works | Files as blobs in the log, served by any node |
| Two nodes with different accounts on one chain agree; an account that is not a writer is refused | works | |
| Dynamic site (HTTP requests to an app) | works | The app is given these headers of the request: `Host`, `Accept`, `Authorization`, `Content-Type`, `Cookie`, `If-None-Match`, `Origin`, `X-CSRF-Token`, `X-Requested-With`. Its own headers reach the client (a cookie, a redirect), except those of the connection and those that bind the browser for the whole address of the node (`Strict-Transport-Security`, `Alt-Svc`, `Clear-Site-Data`, a cookie with `Domain=`). A log written before v0.11 cannot be read by this version: a call has one more field. **A request that changes something is written to the log with its body and these headers, for everyone to read and for good**: a password, a session cookie or a token sent with a `POST` is public until private data is there |
| `serv.yaml` with several apps, `serv up` | works | |
| `docker-compose.yml` | not yet | |
| Custom domain, TLS | not yet | |

## Trust

| What | State | Notes |
|---|---|---|
| A wrong result of bare machine code is proven wrong on the chain | works | Local chain |
| The same for a Linux program | not yet | The judge on the chain does not know Linux mode |
| Rent: an app is paid for by the hour, in advance, in a token of the chain (a stablecoin); the people who use the app pay nothing | works, in part | `contracts/ServRent.sol`, `serv rent deploy`, `pay`, `status`. One rate for every app, set by one account (the keeper) and never below a floor fixed when the contract is put on the chain. An app is the log contract it lives in and its name there, so nobody rides on hours paid for the same name elsewhere. Anyone may pay for an app. A node started with a rent contract serves an app (HTTP and Redis clients) only while its rent is paid; `/_serv/status` is always served. Asking rent is the choice of whoever runs the node: a node started without a rent contract serves for nothing. The token must move exactly what is asked: one that keeps a fee on a transfer or changes balances by itself is the wrong one. Not there yet: a rate by size (memory, storage, traffic), a floor computed from real costs, paying the nodes that did the work (the keeper collects), money back for hours not used, and a node that stops replaying a log nobody pays for. Checked on a local chain with a test token only, never with a real stablecoin |
| A network of nodes with stakes | not yet | |
| Private data | not yet | |
| A public test network | not yet | |

## Order of work

By how many people each one unblocks: `docker-compose.yml`; more than one process in a container.

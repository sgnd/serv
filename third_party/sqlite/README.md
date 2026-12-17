# sqlite

SQLite as Go code, which counts its own work.

This is a copy of `github.com/ncruces/go-sqlite3-wasm/v6` v6.8.35500 (MIT No Attribution, see `LICENSE`; SQLite itself is in the public domain). `go.mod` of the repository puts it in the place of the original.

- Why: a node has to charge a statement for what it takes, and stop it at a limit, at the same point on every computer. SQLite counts the steps of its own machine, but one such step can be a search through a text of any length.
- What is different: each turn of a loop, and every 32 bytes that are copied or compared, count as one. `work.go` holds the count.
- Also different: a statement that needs a deeper stack than SQLite has stops with an error, where the original writes beside its memory; and what SQLite takes from chance follows from a seed, so it is the same on every computer. Nothing else is changed.
- `sqlite3.go` and `libc.go` are made by the program in `meter` from the original. Do not edit them. For a new version, get it with `go mod download` and run `go run ./meter <its folder> .` in this folder.
- Another version counts differently: all nodes have to change together.

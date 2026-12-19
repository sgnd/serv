module github.com/sgnd/serv

go 1.27.5

require (
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1
	github.com/ncruces/go-sqlite3 v0.39.0
	github.com/ncruces/go-sqlite3-wasm/v6 v6.8.35500
	github.com/tetratelabs/wazero v1.12.0
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/crypto v0.62.0
)

require (
	github.com/ncruces/julianday v1.0.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

replace github.com/ncruces/go-sqlite3-wasm/v6 => ./third_party/sqlite

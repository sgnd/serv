// A program that writes what Python writes when it compiles modules: a small
// one, and one that is kept in blocks. It writes other files too.
package main

import (
	"bytes"
	"os"
)

func main() {
	if err := os.MkdirAll("lib/__pycache__", 0o755); err != nil {
		panic(err)
	}
	large := bytes.Repeat([]byte("0123456789abcdef"), 10_000)
	for name, data := range map[string][]byte{
		"lib/__pycache__/small.cpython-313.pyc": []byte("small"),
		"lib/__pycache__/large.cpython-313.pyc": large,
		"lib/__pycache__/other.txt":             large,
		"lib/large.pyc":                         large,
	} {
		if err := os.WriteFile(name, data, 0o644); err != nil {
			panic(err)
		}
	}
}

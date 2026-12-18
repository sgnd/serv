package wasm

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

// The code of apps that ran once is not kept for ever, and what runs is.
func TestOldCodeIsForgotten(t *testing.T) {
	r, err := New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(t.Context())
	code := func(i int) []byte { // a module with nothing but a section of its own
		name := fmt.Sprintf("%06d", i) // and one byte of data
		return append([]byte("\x00asm\x01\x00\x00\x00\x00"), append([]byte{byte(len(name) + 2), byte(len(name))}, name+"."...)...)
	}
	first, err := r.entries.compile(sha256.Sum256(code(0)), code(0))
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 3*maxCompiled; i++ {
		m, err := r.entries.compile(sha256.Sum256(code(i)), code(i))
		if err != nil {
			t.Fatal(err)
		}
		r.entries.leave(m)
	}
	if n := len(r.entries.compiled); n > maxCompiled {
		t.Errorf("%d are kept", n)
	}
	if r.entries.compiled[sha256.Sum256(code(0))] != first {
		t.Error("the one that runs is gone")
	}
}

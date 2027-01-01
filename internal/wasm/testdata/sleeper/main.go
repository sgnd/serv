//go:build wasip1

// Sleeper is an app for the tests of serv's WASI. It reads the wall clock,
// sleeps, waits for a timer, draws random bytes and numbers, writes to
// standard output, and answers with what it saw.
package main

import (
	"crypto/rand"
	"fmt"
	mathrand "math/rand/v2"
	"time"

	"github.com/sgnd/serv/sdk/go/serv"
)

//go:wasmexport serv_call
func call() {
	serv.Serve(func([]byte) []byte {
		start := time.Now()
		time.Sleep(50 * time.Millisecond)
		<-time.NewTimer(10 * time.Millisecond).C
		slept := time.Since(start)
		var b [8]byte
		_, _ = rand.Read(b[:])
		fmt.Println("told to who runs the node")
		return fmt.Appendf(nil, "%d %v %x %d", start.Unix(), slept >= 60*time.Millisecond, b, mathrand.Uint64())
	})
}

func main() {}

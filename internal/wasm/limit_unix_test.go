// The race detector makes wazero's compiler 5 to 16 times slower, so a time
// says nothing there.

//go:build unix && !race

package wasm

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"syscall"
	"testing"
	"time"
)

// compileBound is T: the CPU time that the compile of code of size bytes may
// take on an Apple M2 when the limit lets the code in. 3 seconds, and one more
// for each MB of code (compileLimit).
func compileBound(size int) time.Duration {
	return 3*time.Second + time.Duration(size)*time.Second/1_000_000
}

// cpuTime is the CPU time the process has used.
func cpuTime(t *testing.T) time.Duration {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// statement is a random piece of f that leaves the stack as it was: an if,
// a br_if, a read, or a block, a loop or an if with an else around more
// pieces. A block or a loop is named by a branch of its own, or by none:
// then one way leads into the block after it. noBranch leaves out a br_if
// to the construct around the piece. depth bounds the nesting, and *left the
// pieces; a run is 1 to 64 pieces long.
func statement(rng *rand.Rand, depth int, left *int, noBranch bool) []byte {
	*left--
	k := rng.IntN(7)
	if depth == 0 || *left <= 0 {
		k %= 3
	}
	switch {
	case k == 0 || k == 1 && noBranch:
		return anIf
	case k == 1:
		return aBrIf
	case k == 2:
		return aRead
	}
	quiet := rng.IntN(2) == 0
	body := func(noBranch bool) []byte {
		var b []byte
		for n := (1 + rng.IntN(8)) << rng.IntN(4); n > 0 && *left > 0; n-- {
			b = append(b, statement(rng, depth-1, left, noBranch)...)
		}
		return b
	}
	switch {
	case k == 3:
		return cat([]byte{0x02, 0x40}, body(quiet), []byte{0x0b})
	case k == 4 && quiet:
		return cat([]byte{0x03, 0x40}, body(true), []byte{0x0b})
	case k == 4:
		return cat([]byte{0x03, 0x40}, body(false), localGet(0), []byte{0x42, 0x7f, 0x51, 0x0d, 0, 0x0b})
	}
	return cat(cond, []byte{0x04, 0x40}, body(false), []byte{0x05}, body(false), []byte{0x0b})
}

// randomModule is a module of one or more functions of random pieces.
func randomModule(rng *rand.Rand) (string, []byte) {
	pieces := 100 << rng.IntN(8) // 100 to 12,800
	depth := rng.IntN(40)
	functions := 1 + rng.IntN(4)*rng.IntN(8)
	var body []byte
	for left := pieces / functions; left > 0; {
		body = append(body, statement(rng, depth, &left, false)...)
	}
	return fmt.Sprintf("random: %d functions of %d pieces, nested %d deep", functions, pieces/functions, depth),
		copies(functions, shape{0, body})
}

// hostile are, for each kind of work that grows faster than the code, the
// largest module of that kind the limit lets in: runs of blocks, reads after
// a run, nests of loops of many locals or globals, values carried into
// loops, a br_table that names one block many times, values live through a
// long loop, many functions. Each is found by the rewrite alone.
func hostile(t *testing.T) []struct {
	name string
	code []byte
} {
	fanIn := func(n int) []byte {
		return recursive(0, cat([]byte{0x02, 0x40, 0x20, 0, 0xa7, 0x0e}, leb(uint64(n)), bytes.Repeat([]byte{0}, n+1), []byte{0x0b}))
	}
	nestRun := func(n int) []byte { // 100 loops in each other, the innermost a run of n ifs
		b := cat(bytes.Repeat([]byte{0x03, 0x40}, 100), bytes.Repeat(anIf, n))
		for range 100 {
			b = cat(b, localGet(0), []byte{0x42, 0x7f, 0x51, 0x0d, 0, 0x0b})
		}
		return recursive(0, b)
	}
	liveLoop := func(n int) []byte { // 100 locals read at the top of a loop of n ifs
		b := []byte{}
		for i := 1; i <= 100; i++ {
			b = cat(b, localGet(0), localSet(i))
		}
		b = cat(b, []byte{0x03, 0x40}, sumAll(100), bytes.Repeat(anIf, n), localGet(0), []byte{0x42, 0x7f, 0x51, 0x0d, 0, 0x0b})
		return recursive(100, b)
	}
	kinds := []struct {
		name string
		of   func(n int) []byte
	}{
		{"ifs one after another", func(n int) []byte { return runOf(anIf, n) }},
		{"br_ifs one after another", func(n int) []byte { return runOf(aBrIf, n) }},
		{"blocks one after another", func(n int) []byte { return runOf(aBlock, n) }},
		{"reads after 1000 br_ifs", func(n int) []byte {
			return recursive(0, cat(bytes.Repeat(aBrIf, 1000), bytes.Repeat(aRead, n)))
		}},
		{"loops in loops, as many locals", func(n int) []byte { return recursive(n, loopNest(n, n).body) }},
		{"loops in loops that read as many locals", func(n int) []byte { return recursive(n, readsIn(n, n).body) }},
		{"globals read in 20 loops", func(n int) []byte { return globalsNest(n, 20) }},
		{"128 values into loops", func(n int) []byte { return recursive(0, stackValues(n).body) }},
		{"labels of a br_table to one block", fanIn},
		{"ifs in 100 loops in each other", nestRun},
		{"ifs in a loop that reads 100 locals", liveLoop},
		{"functions of 1000 ifs", func(n int) []byte { return copies(n, shape{0, bytes.Repeat(anIf, 1000)}) }},
		{"blocks no branch names, each of 50 blocks", func(n int) []byte { return quietRuns(n, 50, false) }},
		{"blocks no branch names, each of 200 blocks", func(n int) []byte { return quietRuns(n, 200, false) }},
		{"loops no branch names, each of 50 blocks", func(n int) []byte { return quietRuns(n, 50, true) }},
	}
	var out []struct {
		name string
		code []byte
	}
	for _, k := range kinds {
		lo, hi := 1, 2 // lo is let in, hi is not
		for ; ; hi *= 2 {
			if _, err := meter(k.of(hi)); err != nil {
				break
			}
			if lo = hi; hi > 1<<22 {
				t.Fatalf("%s: let in at %d", k.name, hi)
			}
		}
		for lo+1 < hi {
			if mid := (lo + hi) / 2; func() bool { _, err := meter(k.of(mid)); return err == nil }() {
				lo = mid
			} else {
				hi = mid
			}
		}
		out = append(out, struct {
			name string
			code []byte
		}{fmt.Sprintf("%d %s, the most the limit lets in", lo, k.name), k.of(lo)})
	}
	return out
}

// Code the limit lets in compiles within T on this computer, whatever its
// shape, and the rewrite gives every computer the same answer for it. The
// modules are the largest of each kind of work the limit lets in, and random
// ones, nested and flat, one function and many, of a fixed seed. The time is the CPU time of the
// compile. By default a module may take four times T, which a pass whose
// work the count missed still passes by far on code this large; with
// SERV_TEST_COMPILE_TIME set it may take T, on more modules.
func TestWhatTheLimitLetsInCompilesInTime(t *testing.T) {
	strict, randoms, slack := os.Getenv("SERV_TEST_COMPILE_TIME") != "", 12, time.Duration(4)
	if strict {
		randoms, slack = 120, 1
	}
	cases := append(hostile(t), []struct {
		name string
		code []byte
	}{ // runs a reader found slow under an earlier count: refused now, or within T
		{"300 blocks no branch names, each of 200 blocks", quietRuns(300, 200, false)},
		{"750 blocks no branch names, each of 50 blocks", quietRuns(750, 50, false)},
		{"400 blocks no branch names, each of 50 blocks", quietRuns(400, 50, false)},
		{"200 blocks no branch names, each of 50 blocks", quietRuns(200, 50, false)},
	}...)
	rng := rand.New(rand.NewPCG(7, 11))
	for range randoms {
		name, code := randomModule(rng)
		cases = append(cases, struct {
			name string
			code []byte
		}{name, code})
	}
	rt := testRuntime(t)
	for _, tc := range cases {
		m, err := meter(tc.code)
		again := make(chan string, 1)
		go func() {
			m2, err2 := meter(tc.code)
			again <- fmt.Sprintf("%v %d %x", err2, m2.work, m2.code)
		}()
		if got := <-again; got != fmt.Sprintf("%v %d %x", err, m.work, m.code) {
			t.Errorf("%s: the rewrite answered twice differently", tc.name)
		}
		if err != nil {
			t.Logf("%s: %d bytes, refused: %.120v", tc.name, len(tc.code), err)
			continue
		}
		start := cpuTime(t)
		compiled, err := rt.CompileModule(context.Background(), m.code)
		took := cpuTime(t) - start
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_ = compiled.Close(context.Background())
		bound := compileBound(len(tc.code))
		t.Logf("%s: %d bytes, %d of %d, compiled in %.2fs of CPU (T %.1fs)", tc.name, len(tc.code), m.work, compileLimit(len(tc.code)), took.Seconds(), bound.Seconds())
		if took > slack*bound {
			t.Errorf("%s: compiled in %v of CPU, above %d times T, %v", tc.name, took, slack, bound)
		}
	}
}

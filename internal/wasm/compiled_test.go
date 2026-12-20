package wasm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"

	"github.com/sgnd/serv/internal/state"
)

// safety ends a test that would hang. No test passes because of it.
const safety = 5 * time.Second

// nothing is (module (memory (export "memory") 1) (func (export "serv_call"))).
var nothing = []byte("\x00asm\x01\x00\x00\x00" +
	"\x01\x04\x01\x60\x00\x00" +
	"\x03\x02\x01\x00" +
	"\x05\x03\x01\x00\x01" +
	"\x07\x16\x02\x06memory\x02\x00\x09serv_call\x00\x00" +
	"\x0a\x04\x01\x02\x00\x0b")

// note is nothing with a section of its own, so that its code, and its hash,
// are another one.
func note(tag string) []byte {
	return append(append([]byte(nil), nothing...), append([]byte{0, byte(len(tag) + 2), byte(len(tag))}, tag+"."...)...)
}

func newTestRuntime(t *testing.T) *Runtime {
	t.Helper()
	r, err := New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	return r
}

// hookedRuntime lets a test stand in for the compile of an engine: it may
// count the compiles, hold one back, make it fail or hand out its own code.
type hookedRuntime struct {
	wazero.Runtime
	compile func(code []byte) (wazero.CompiledModule, error)
}

func (h hookedRuntime) CompileModule(_ context.Context, code []byte) (wazero.CompiledModule, error) {
	return h.compile(code)
}

// hook makes the compile of the entries engine observable. before runs when a
// compile begins, may wait, and is followed by the real compile. Call it
// before any call runs.
func hook(r *Runtime, before func(code []byte)) {
	inner := r.entries.rt
	r.entries.rt = hookedRuntime{inner, func(code []byte) (wazero.CompiledModule, error) {
		before(code)
		return inner.CompileModule(context.Background(), code)
	}}
}

// waitFor returns when cond holds. It spins on the condition, not on the clock.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(safety)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
		runtime.Gosched()
	}
}

// within receives from ch. The limit only ends a test that would hang.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(safety):
		t.Fatalf("gave up waiting for %s", what)
		panic("not reached: Fatalf ends the test")
	}
}

// holders is how many calls hold the code of hash, and the compile of it counts
// as one. A lock that is held counts as zero: code that compiles under the lock
// then makes a test give up, where a plain Lock would hang it.
func holders(e *engine, hash [32]byte) int {
	if !e.mu.TryLock() {
		return 0
	}
	defer e.mu.Unlock()
	if m := e.compiled[hash]; m != nil {
		return m.running
	}
	return 0
}

func run(r *Runtime, code []byte) error {
	_, err := r.Run(sha256.Sum256(code), code, state.Request{}, nil)
	return err
}

// While the code of one app compiles, the calls of an app that is compiled
// already go on.
func TestACompileDoesNotHoldOtherApps(t *testing.T) {
	r := newTestRuntime(t)
	large := note("large")
	began, release := make(chan struct{}), make(chan struct{})
	hook(r, func(code []byte) {
		if bytes.Equal(code, large) {
			close(began)
			<-release
		}
	})
	if err := run(r, nothing); err != nil { // compiled once, and kept
		t.Fatal(err)
	}

	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()

	largeDone := make(chan error, 1)
	go func() { largeDone <- run(r, large) }()
	within(t, began, "the large module to begin to compile")
	otherDone := make(chan error, 1)
	go func() { otherDone <- run(r, nothing) }()
	if err := within(t, otherDone, "a call of an app that is compiled, while another compiles"); err != nil {
		t.Fatal(err)
	}
	letGo()
	if err := within(t, largeDone, "the large module"); err != nil {
		t.Fatal(err)
	}
}

// Two calls that need the same code compile it once: the second waits for the
// first and runs the same compiled code.
func TestTwoCallsCompileTheSameCodeOnce(t *testing.T) {
	r := newTestRuntime(t)
	app := note("shared")
	hash := sha256.Sum256(app)
	var compiles atomic.Int32
	began, release := make(chan struct{}), make(chan struct{})
	hook(r, func(code []byte) {
		if compiles.Add(1) == 1 {
			close(began)
			<-release
		}
	})

	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()

	errs := make(chan error, 2)
	go func() { errs <- run(r, app) }()
	within(t, began, "the compile to begin")
	go func() { errs <- run(r, app) }()
	waitFor(t, "the second call to wait for the compile", func() bool { return holders(r.entries, hash) == 2 })
	letGo()
	for range 2 {
		if err := within(t, errs, "a call to end"); err != nil {
			t.Error(err)
		}
	}
	if n := compiles.Load(); n != 1 {
		t.Errorf("%d compiles of the same code", n)
	}
	r.entries.mu.Lock()
	defer r.entries.mu.Unlock()
	if len(r.entries.compiled) != 1 || r.entries.compiled[hash] == nil || r.entries.compiled[hash].running != 0 {
		t.Errorf("kept %d, and the one for this code is %+v", len(r.entries.compiled), r.entries.compiled[hash])
	}
}

// Code that does not compile leaves nothing behind, a call that waited for it
// gets its error, and the next call tries again.
func TestAFailedCompileLeavesNothing(t *testing.T) {
	r := newTestRuntime(t)
	bad := []byte("this is not a module")
	hash := sha256.Sum256(bad)
	var compiles atomic.Int32
	began, release := make(chan struct{}), make(chan struct{})
	hook(r, func(code []byte) {
		if compiles.Add(1) == 1 {
			close(began)
			<-release
		}
	})
	kept := func() (int, int) {
		r.entries.mu.Lock()
		defer r.entries.mu.Unlock()
		return len(r.entries.compiled), r.entries.bytes
	}

	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()

	errs := make(chan error, 2)
	go func() { errs <- run(r, bad) }()
	within(t, began, "the compile to begin")
	go func() { errs <- run(r, bad) }()
	waitFor(t, "the second call to wait for the compile", func() bool { return holders(r.entries, hash) == 2 })
	letGo()
	for range 2 {
		if err := within(t, errs, "a call to end"); err == nil || !strings.Contains(err.Error(), "not a valid WebAssembly module") {
			t.Errorf("ended with %v", err)
		}
	}
	if n, size := kept(); n != 0 || size != 0 {
		t.Errorf("a failed compile left %d apps and %d bytes", n, size)
	}
	if n := compiles.Load(); n != 1 {
		t.Errorf("%d compiles for two calls that waited on one", n)
	}
	if err := run(r, bad); err == nil {
		t.Error("the same code compiled the second time")
	}
	if n := compiles.Load(); n != 2 {
		t.Errorf("%d compiles after a call that came later, want 2: it has to try again", n)
	}
	if n, size := kept(); n != 0 || size != 0 {
		t.Errorf("a failed compile left %d apps and %d bytes", n, size)
	}
}

// A compile that panics must not leave the calls that wait for it waiting for ever.
func TestACompileThatPanicsLeavesNoOneWaiting(t *testing.T) {
	r := newTestRuntime(t)
	app := note("panics")
	hash := sha256.Sum256(app)
	var compiles atomic.Int32
	began, release := make(chan struct{}), make(chan struct{})
	hook(r, func(code []byte) {
		if compiles.Add(1) == 1 {
			close(began)
			<-release
			panic("the compiler broke")
		}
	})

	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()

	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_ = run(r, app)
	}()
	within(t, began, "the compile to begin")
	waiterPanicked := make(chan any, 1)
	go func() {
		defer func() { waiterPanicked <- recover() }()
		_ = run(r, app)
	}()
	waitFor(t, "the second call to wait for the compile", func() bool { return holders(r.entries, hash) == 2 })
	letGo()
	if p := within(t, waiterPanicked, "the call that waits for a compile that panicked"); p != "the compiler broke" {
		t.Errorf("a call that waited for a compile that broke got %v, not the panic of the compile", p)
	}
	if p := within(t, panicked, "the call that compiled"); p != "the compiler broke" {
		t.Errorf("the call that compiled got %v, not the panic of the compile", p)
	}
	r.entries.mu.Lock()
	n := len(r.entries.compiled)
	r.entries.mu.Unlock()
	if n != 0 {
		t.Errorf("a compile that panicked left %d apps", n)
	}
	if err := run(r, app); err != nil {
		t.Errorf("the next call: %v", err)
	}
}

// The code of apps that ran once is not kept for ever, and what runs is.
func TestOldCodeIsForgotten(t *testing.T) {
	t.Run("by count", func(t *testing.T) {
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
	})

	// Few apps, much code: three of 100 MiB are more than 256 MiB. The code is
	// a block of zeros that is never read, and a compile hands out a stand-in
	// that notes when it is closed.
	t.Run("by bytes", func(t *testing.T) {
		const big = 100 << 20
		r := newTestRuntime(t)
		stand := map[byte]*standIn{}
		r.entries.rt = hookedRuntime{r.entries.rt, func(code []byte) (wazero.CompiledModule, error) {
			s := &standIn{}
			stand[code[0]] = s
			return s, nil
		}}
		code := make([]byte, big) // one block for all; its first byte names the code
		take := func(i byte) *module {
			t.Helper()
			code[0] = i
			m, err := r.entries.compile([32]byte{i}, code)
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
		kept := func() (n, size int) {
			r.entries.mu.Lock()
			defer r.entries.mu.Unlock()
			return len(r.entries.compiled), r.entries.bytes
		}
		check := func(what string, wantKept, wantBytes int, closed ...byte) {
			t.Helper()
			if n, size := kept(); n != wantKept || size != wantBytes {
				t.Errorf("%s: %d apps and %d bytes kept, want %d and %d", what, n, size, wantKept, wantBytes)
			}
			for i, s := range stand {
				want := slices.Contains(closed, i)
				if s.closed != want {
					t.Errorf("%s: code %d closed = %v, want %v", what, i, s.closed, want)
				}
			}
		}

		r.entries.leave(take(0))
		r.entries.leave(take(1))
		check("two fit", 2, 2*big)

		running := take(2) // 300 MiB would be kept: the oldest of the idle code goes
		check("a third", 2, 2*big, 0)

		r.entries.leave(take(3)) // code 1 is idle and older than 3; 2 runs and stays
		check("a fourth", 2, 2*big, 0, 1)

		held := take(4) // 2 and 4 run, 3 is idle and goes
		check("a fifth", 2, 2*big, 0, 1, 3)

		take(5) // 2, 4 and 5 run: nothing may go, the bound is passed for now
		check("all run", 3, 3*big, 0, 1, 3)

		r.entries.leave(running)
		r.entries.leave(held)
		take(6) // 2 and 4 are idle now, 5 and 6 run: 2 and 4 go, in that order, until 6 fits
		check("idle again", 2, 2*big, 0, 1, 2, 3, 4)
		if r.entries.compiled[[32]byte{5}] == nil {
			t.Error("the code that runs is gone")
		}
	})
}

// standIn is a compiled module that does nothing but note that it was closed.
type standIn struct {
	wazero.CompiledModule // nil: nothing else is called
	closed                bool
}

func (s *standIn) Close(context.Context) error { s.closed = true; return nil }

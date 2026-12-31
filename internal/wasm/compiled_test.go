package wasm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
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

// hookedRuntime lets a test stand in for the compile of a runtime: it may
// count the compiles, hold one back, make it fail or hand out its own code.
type hookedRuntime struct {
	wazero.Runtime
	compile func(code []byte) (wazero.CompiledModule, error)
}

func (h hookedRuntime) CompileModule(_ context.Context, code []byte) (wazero.CompiledModule, error) {
	return h.compile(code)
}

// hook makes the compile of a runtime observable. before runs when a compile
// begins, with the code as meter rewrote it, may wait, and is followed by the
// real compile. Call it before any call runs.
func hook(r *Runtime, before func(code []byte)) {
	hookCompile(r, func(inner wazero.Runtime, code []byte) (wazero.CompiledModule, error) {
		before(code)
		return inner.CompileModule(context.Background(), code)
	})
}

// hookCompile lets compile stand in for the compile of every module, in the
// wazero runtime that the module gets.
func hookCompile(r *Runtime, compile func(inner wazero.Runtime, code []byte) (wazero.CompiledModule, error)) {
	engine := r.engine
	r.engine = func(ctx context.Context) (wazero.Runtime, error) {
		inner, err := engine(ctx)
		if err != nil {
			return nil, err
		}
		return hookedRuntime{inner, func(code []byte) (wazero.CompiledModule, error) { return compile(inner, code) }}, nil
	}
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
func holders(r *Runtime, hash [32]byte) int {
	if !r.mu.TryLock() {
		return 0
	}
	defer r.mu.Unlock()
	if m := r.compiled[hash]; m != nil {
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
		if bytes.Equal(code, mustMeter(t, large)) {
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
	waitFor(t, "the second call to wait for the compile", func() bool { return holders(r, hash) == 2 })
	letGo()
	for range 2 {
		if err := within(t, errs, "a call to end"); err != nil {
			t.Error(err)
		}
	}
	if n := compiles.Load(); n != 1 {
		t.Errorf("%d compiles of the same code", n)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.compiled) != 1 || r.compiled[hash] == nil || r.compiled[hash].running != 0 {
		t.Errorf("kept %d, and the one for this code is %+v", len(r.compiled), r.compiled[hash])
	}
}

// Code that does not compile leaves nothing behind, a call that waited for it
// gets its error, and the next call tries again. The rewrite takes this code,
// a function that ends without the i32 it gives; wazero does not.
func TestAFailedCompileLeavesNothing(t *testing.T) {
	r := newTestRuntime(t)
	bad := wasm(sec(secType, functype("", tI32)), sec(secFunction, leb(0)), sec(secCode, code(noLocals(), 0x0b)))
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
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.compiled), r.bytes
	}

	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()

	errs := make(chan error, 2)
	go func() { errs <- run(r, bad) }()
	within(t, began, "the compile to begin")
	go func() { errs <- run(r, bad) }()
	waitFor(t, "the second call to wait for the compile", func() bool { return holders(r, hash) == 2 })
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

// Code whose steps serv does not count is refused at the call, with the
// reason, before it compiles, and leaves nothing behind.
func TestCodeTheRewriteRefusesFailsTheCall(t *testing.T) {
	r := newTestRuntime(t)
	var compiles atomic.Int32
	hook(r, func([]byte) { compiles.Add(1) })
	started := wasm(sec(secType, functype("", "")), sec(secFunction, leb(0)), raw(secStart, leb(0)),
		sec(secCode, code(noLocals(), 0x0b)))
	err := run(r, started)
	if err == nil || err.Error() != "serv does not count the steps of a start function: it runs before serv can give it units" {
		t.Errorf("ended with %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := compiles.Load(); n != 0 || len(r.compiled) != 0 || r.bytes != 0 {
		t.Errorf("%d compiles, %d apps and %d bytes kept", n, len(r.compiled), r.bytes)
	}
}

// The check refuses what a node refuses before any code of the app runs: what
// the rewrite refuses, a module wazero's compiler refuses, and one it cannot
// start as an app. It gives the reason the call fails with, and passes code
// that runs.
func TestTheCheckRefusesWhatFailsBeforeAnAppRuns(t *testing.T) {
	noCall := wasm(sec(secType, functype("", "")), sec(secFunction, leb(0)), memory1,
		sec(secExport, export("call", 0, 0)), sec(secCode, code(noLocals(), 0x0b)))
	farData := wasm(sec(secType, functype("", "")), sec(secFunction, leb(0)), memory1,
		sec(secExport, export("serv_call", 0, 0)), sec(secCode, code(noLocals(), 0x0b)),
		sec(secData, cat(leb(0), i32c(65536), []byte{0x0b}, str("past the end"))))
	for _, tc := range []struct {
		name    string
		code    []byte
		refused bool
	}{
		{"it is empty", nil, true},
		{"it is text", []byte("plain text, not a module"), true},
		{"its types are wrong", app(nil, nil, 0x6a), true}, // i32.add of nothing
		{"it imports a function no node has", app([]imported{{"env", "nope", "", ""}}, nil), true},
		{"it imports a function of serv with another type", app([]imported{{"serv", "now", tI32, ""}}, nil), true},
		{"it exports no serv_call", noCall, true},
		{"its data is past the end of its memory", farData, true},
		{"it does nothing", nothing, false},
		{"it calls 4 deep", deepTo(3), false},
		{"it asks for the time", app([]imported{now}, nil, 0x10, 0, 0x1a), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran := run(newTestRuntime(t), tc.code)
			checked := Check(tc.code)
			switch {
			case !tc.refused && (ran != nil || checked != nil):
				t.Errorf("the call: %v; the check: %v", ran, checked)
			case tc.refused && (ran == nil || checked == nil || checked.Error() != ran.Error()):
				t.Errorf("the call: %v\nthe check: %v", ran, checked)
			}
		})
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
	waitFor(t, "the second call to wait for the compile", func() bool { return holders(r, hash) == 2 })
	letGo()
	if p := within(t, waiterPanicked, "the call that waits for a compile that panicked"); p != "the compiler broke" {
		t.Errorf("a call that waited for a compile that broke got %v, not the panic of the compile", p)
	}
	if p := within(t, panicked, "the call that compiled"); p != "the compiler broke" {
		t.Errorf("the call that compiled got %v, not the panic of the compile", p)
	}
	r.mu.Lock()
	n := len(r.compiled)
	r.mu.Unlock()
	if n != 0 {
		t.Errorf("a compile that panicked left %d apps", n)
	}
	if err := run(r, app); err != nil {
		t.Errorf("the next call: %v", err)
	}
}

// The code of an app that a node lets go of is forgotten, but not while a call
// runs it; a later call compiles it again.
func TestCodeIsDropped(t *testing.T) {
	r := newTestRuntime(t)
	app := note("dropped")
	hash := sha256.Sum256(app)
	r.Drop(hash) // it is not there: nothing happens
	m, err := r.compile(hash, app)
	if err != nil {
		t.Fatal(err)
	}
	r.Drop(hash)
	if r.compiled[hash] != m {
		t.Error("the code that runs is gone")
	}
	r.leave(m)
	r.Drop(hash)
	if len(r.compiled) != 0 || r.bytes != 0 {
		t.Errorf("%d apps and %d bytes are kept", len(r.compiled), r.bytes)
	}
	if err := run(r, app); err != nil {
		t.Errorf("a call after that: %v", err)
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
		first, err := r.compile(sha256.Sum256(code(0)), code(0))
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i < 3*maxCompiled; i++ {
			m, err := r.compile(sha256.Sum256(code(i)), code(i))
			if err != nil {
				t.Fatal(err)
			}
			r.leave(m)
		}
		if n := len(r.compiled); n > maxCompiled {
			t.Errorf("%d are kept", n)
		}
		if r.compiled[sha256.Sum256(code(0))] != first {
			t.Error("the one that runs is gone")
		}
	})

	// Few apps, much code: three of 100 MiB are more than 256 MiB. Code that
	// large is refused before it compiles, so the test takes the place of the
	// compile: it ends an entry with a stand-in that notes when it is closed.
	t.Run("by bytes", func(t *testing.T) {
		const big = 100 << 20
		r := newTestRuntime(t)
		stand := map[byte]*standIn{}
		take := func(i byte) *module {
			t.Helper()
			m, mine, err := r.enter([32]byte{i}, big)
			if err != nil {
				t.Fatal(err)
			}
			if mine {
				stand[i] = &standIn{}
				r.end([32]byte{i}, m, stand[i], nil, 0, nil)
			}
			return m
		}
		kept := func() (n, size int) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return len(r.compiled), r.bytes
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

		r.leave(take(0))
		r.leave(take(1))
		check("two fit", 2, 2*big)

		running := take(2) // 300 MiB would be kept: the oldest of the idle code goes
		check("a third", 2, 2*big, 0)

		r.leave(take(3)) // code 1 is idle and older than 3; 2 runs and stays
		check("a fourth", 2, 2*big, 0, 1)

		held := take(4) // 2 and 4 run, 3 is idle and goes
		check("a fifth", 2, 2*big, 0, 1, 3)

		take(5) // 2, 4 and 5 run: nothing may go, the bound is passed for now
		check("all run", 3, 3*big, 0, 1, 3)

		r.leave(running)
		r.leave(held)
		take(6) // 2 and 4 are idle now, 5 and 6 run: 2 and 4 go, in that order, until 6 fits
		check("idle again", 2, 2*big, 0, 1, 2, 3, 4)
		if r.compiled[[32]byte{5}] == nil {
			t.Error("the code that runs is gone")
		}
	})
}

// A runtime that cannot be made is a failure of this computer, not of the app:
// the call that compiles panics with it, as every call that waits for that
// compile does, so that the node stops.
func TestNoRuntimeForACompileStopsTheCall(t *testing.T) {
	r := newTestRuntime(t)
	r.engine = func(context.Context) (wazero.Runtime, error) { return nil, errors.New("no maps left") }
	p := func() (p any) {
		defer func() { p = recover() }()
		_ = run(r, nothing)
		return nil
	}()
	if failed, ok := p.(error); !ok || !errors.Is(failed, state.ErrThisComputer) {
		t.Errorf("the call ended with %v, not with a failure of this computer", p)
	}
	r.mu.Lock()
	n := len(r.compiled)
	r.mu.Unlock()
	if n != 0 {
		t.Errorf("it left %d apps", n)
	}
}

// A compile that fails, and one that ends after the runtime of apps closed,
// close the wazero runtime they got.
func TestACompileThatKeepsNothingClosesItsRuntime(t *testing.T) {
	t.Run("it fails", func(t *testing.T) {
		r := newTestRuntime(t)
		closed := noteRuntimes(r)
		bad := wasm(sec(secType, functype("", tI32)), sec(secFunction, leb(0)), sec(secCode, code(noLocals(), 0x0b)))
		if err := run(r, bad); err == nil {
			t.Fatal("code that does not compile ran")
		}
		if got := closed(); !slices.Equal(got, []bool{true}) {
			t.Errorf("of the runtimes made, closed: %v", got)
		}
	})
	t.Run("it ends after Close", func(t *testing.T) {
		r := newTestRuntime(t)
		closed := noteRuntimes(r)
		began, release := make(chan struct{}), make(chan struct{})
		hook(r, func([]byte) {
			close(began)
			<-release
		})
		done := make(chan error, 1)
		go func() { done <- run(r, nothing) }()
		within(t, began, "the compile to begin")
		err := r.Close(t.Context())
		close(release)
		if err != nil {
			t.Fatal(err)
		}
		if err := within(t, done, "the call"); err == nil {
			t.Error("a call ran after the runtime of apps closed")
		}
		if got := closed(); !slices.Equal(got, []bool{true}) {
			t.Errorf("of the runtimes made, closed: %v", got)
		}
	})
}

// noteRuntimes has each wazero runtime r makes note when it is closed. Call it
// before any call runs; it tells, for each runtime made, whether it was.
func noteRuntimes(r *Runtime) func() []bool {
	var mu sync.Mutex
	var made []*atomic.Bool
	engine := r.engine
	r.engine = func(ctx context.Context) (wazero.Runtime, error) {
		rt, err := engine(ctx)
		if err != nil {
			return nil, err
		}
		closed := new(atomic.Bool)
		mu.Lock()
		made = append(made, closed)
		mu.Unlock()
		return notedRuntime{rt, closed}, nil
	}
	return func() []bool {
		mu.Lock()
		defer mu.Unlock()
		out := make([]bool, len(made))
		for i, c := range made {
			out[i] = c.Load()
		}
		return out
	}
}

// notedRuntime is a wazero runtime that notes that it was closed.
type notedRuntime struct {
	wazero.Runtime
	closed *atomic.Bool
}

func (n notedRuntime) Close(ctx context.Context) error {
	n.closed.Store(true)
	return n.Runtime.Close(ctx)
}

// What wazero keeps of the code of an app, its function types too, goes when
// the code is forgotten. Each module here declares as many types as it may,
// each of as many values, and none that another declares. Once as many modules
// as are kept have been forgotten, the heap does not grow with more.
func TestForgottenCodeLeavesNoTypes(t *testing.T) {
	r := newTestRuntime(t)
	kinds := []byte{0x7f, 0x7e, 0x7d, 0x7c} // i32, i64, f32, f64
	module := func(k int) []byte {
		types := make([][]byte, maxTypes)
		for j := range types { // the parameters spell k*maxTypes+j in base 4
			params := bytes.Repeat(kinds[:1], maxTypeValues)
			for i, n := 0, k*maxTypes+j; n > 0; i, n = i+1, n/4 {
				params[i] = kinds[n%4]
			}
			types[j] = functype(string(params), "")
		}
		return wasm(sec(secType, types...))
	}
	compile := func(from, to int) {
		t.Helper()
		for k := from; k < to; k++ {
			code := module(k)
			m, err := r.compile(sha256.Sum256(code), code)
			if err != nil {
				t.Fatal(err)
			}
			r.leave(m)
		}
	}
	heap := func() uint64 {
		runtime.GC()
		var s runtime.MemStats
		runtime.ReadMemStats(&s)
		return s.HeapAlloc
	}
	compile(0, 2*maxCompiled)
	before := heap()
	compile(2*maxCompiled, 5*maxCompiled)
	after := heap()
	// The text of the types of one module is about 400 KiB: of the modules
	// compiled between, all kept would be more than 70 MiB.
	const allowed = 16 << 20
	if after > before+allowed {
		t.Errorf("the heap grew by %d MiB over %d modules that were forgotten", (after-before)>>20, 3*maxCompiled)
	}
}

// standIn is the runtime of a module that does nothing but note that it was
// closed.
type standIn struct {
	wazero.Runtime // nil: nothing else is called
	closed         bool
}

func (s *standIn) Close(context.Context) error { s.closed = true; return nil }

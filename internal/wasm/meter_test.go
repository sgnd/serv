package wasm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// The tests build modules from bytes with these helpers, so that what a module
// holds is in the test, next to a comment in the text form.

func leb(v uint64) []byte {
	var b []byte
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// vec is a vector: its length, then its items.
func vec(items ...[]byte) []byte { return cat(leb(uint64(len(items))), cat(items...)) }

// sec is a section of a vector of items.
func sec(id byte, items ...[]byte) []byte { return raw(id, vec(items...)) }

func raw(id byte, payload []byte) []byte { return cat([]byte{id}, leb(uint64(len(payload))), payload) }

func wasm(sections ...[]byte) []byte { return cat([]byte("\x00asm\x01\x00\x00\x00"), cat(sections...)) }

func str(s string) []byte { return cat(leb(uint64(len(s))), []byte(s)) }

func functype(params, results string) []byte {
	return cat([]byte{0x60}, str(params), str(results))
}

// code is the code of one function: no locals but the given declarations.
func code(locals []byte, body ...byte) []byte {
	b := cat(locals, body)
	return cat(leb(uint64(len(b))), b)
}

func export(name string, kind byte, index uint64) []byte {
	return cat(str(name), []byte{kind}, leb(index))
}

func noLocals() []byte { return leb(0) }

// The value types, as one-byte strings for functype.
const (
	tI32 = "\x7f"
	tI64 = "\x7e"
)

var memory1 = sec(secMemory, []byte{0, 1})

// sum is (func (export "f") (param $n i32) (result i32) (local $s i32)
//
//	(block (loop
//	  (br_if 1 (i32.eqz (local.get $n)))
//	  (local.set $s (i32.add (local.get $s) (local.get $n)))
//	  (local.set $n (i32.sub (local.get $n) (i32.const 1)))
//	  (br 0)))
//	(local.get $s))
var sum = wasm(
	sec(secType, functype(tI32, tI32)),
	sec(secFunction, leb(0)),
	sec(secExport, export("f", 0, 0)),
	sec(secCode, code(vec(cat(leb(1), []byte{i32})),
		0x02, 0x40, 0x03, 0x40,
		0x20, 0, 0x45, 0x0d, 1,
		0x20, 1, 0x20, 0, 0x6a, 0x21, 1,
		0x20, 0, 0x41, 1, 0x6b, 0x21, 0,
		0x0c, 0, 0x0b, 0x0b,
		0x20, 1, 0x0b)),
)

// choose is (func (export "f") (param i32) (result i32)
//
//	(block (block (block (br_table 0 1 2 (local.get 0))))
//	  (return (i32.const 10)))
//	  (return (i32.const 20)))
//	(i32.const 30))
var choose = wasm(
	sec(secType, functype(tI32, tI32)),
	sec(secFunction, leb(0)),
	sec(secExport, export("f", 0, 0)),
	sec(secCode, code(noLocals(),
		0x02, 0x40, 0x02, 0x40, 0x02, 0x40,
		0x20, 0, 0x0e, 2, 0, 1, 2, 0x0b,
		0x41, 10, 0x0f, 0x0b,
		0x41, 20, 0x0f, 0x0b,
		0x41, 30, 0x0b)),
)

// either is (func (export "f") (param i32) (result i32)
//
//	(if (result i32) (local.get 0)
//	  (then (i32.const 1))
//	  (else (i32.add (i32.const 2) (i32.const 3)))))
var either = wasm(
	sec(secType, functype(tI32, tI32)),
	sec(secFunction, leb(0)),
	sec(secExport, export("f", 0, 0)),
	sec(secCode, code(noLocals(),
		0x20, 0, 0x04, 0x7f, 0x41, 1, 0x05, 0x41, 2, 0x41, 3, 0x6a, 0x0b, 0x0b)),
)

// calls is
//
//	(import "env" "take" (func $take (param i64)))
//	(table 1 funcref) (elem (i32.const 0) $double)
//	(func (export "f") (param i32) (result i32) (call $double (local.get 0)))
//	(func $double (param i32) (result i32) (i32.mul (local.get 0) (i32.const 2)))
//	(func (export "g") (param i32) (result i32) (call_indirect (type 1) (local.get 0) (i32.const 0)))
//	(func (export "h") (param i32) (result i32) (call $take (i64.const 100)) (i32.const 7))
var calls = wasm(
	sec(secType, functype(tI64, ""), functype(tI32, tI32)),
	sec(secImport, cat(str("env"), str("take"), []byte{0}, leb(0))),
	sec(secFunction, leb(1), leb(1), leb(1), leb(1)),
	sec(secTable, []byte{funcref, 0, 1}),
	sec(secExport, export("f", 0, 1), export("g", 0, 3), export("h", 0, 4)),
	sec(secElement, cat(leb(0), []byte{0x41, 0, 0x0b}, vec(leb(2)))),
	sec(secCode,
		code(noLocals(), 0x20, 0, 0x10, 2, 0x0b),
		code(noLocals(), 0x20, 0, 0x41, 2, 0x6c, 0x0b),
		code(noLocals(), 0x20, 0, 0x41, 0, 0x11, 1, 0, 0x0b),
		code(noLocals(), 0x42, 0xe4, 0x00, 0x10, 0, 0x41, 7, 0x0b)),
)

// exitBy is (func (export "f") (param i32) (result i32) (call $g (local.get 0)))
// with $g of the given body, (param i32) (result i32). The branches of the
// bodies below leave $g by its own label, so the counter must be stored
// before they leave, or $g gives its units back to f.
func exitBy(g ...byte) []byte {
	return wasm(
		sec(secType, functype(tI32, tI32)),
		sec(secFunction, leb(0), leb(0)),
		sec(secExport, export("f", 0, 0)),
		sec(secCode,
			code(noLocals(), 0x20, 0, 0x10, 1, 0x0b),
			code(noLocals(), g...)),
	)
}

// pair is (func (export "f") (param i32) (result i32 i32)
// (return (local.get 0) (i32.add (local.get 0) (i32.const 1)))) and
// (func (export "g") (result i64 i64) (i64.const 1) (i64.const 2)). The block
// of the body of f gets a type of its own, after those of the module; that of
// g has the type of g.
var pair = wasm(
	sec(secType, functype(tI32, tI32+tI32), functype("", tI64+tI64)),
	sec(secFunction, leb(0), leb(1)),
	sec(secExport, export("f", 0, 0), export("g", 0, 1)),
	sec(secCode,
		code(noLocals(), 0x20, 0, 0x20, 0, 0x41, 1, 0x6a, 0x0f, 0x0b),
		code(noLocals(), 0x42, 1, 0x42, 2, 0x0b)),
)

// grows is (memory 1 2) (func (export "f") (param i32) (result i32)
// (memory.grow (local.get 0))) and (func (export "fill") (param i32) (result i32)
// (memory.fill (i32.const 0) (i32.const 7) (local.get 0)) (i32.const 0)).
var grows = wasm(
	sec(secType, functype(tI32, tI32)),
	sec(secFunction, leb(0), leb(0)),
	sec(secMemory, []byte{1, 1, 2}),
	sec(secExport, export("f", 0, 0), export("fill", 0, 1)),
	sec(secCode,
		code(noLocals(), 0x20, 0, 0x40, 0, 0x0b),
		code(noLocals(), 0x41, 0, 0x41, 7, 0x20, 0, 0xfc, 11, 0, 0x41, 0, 0x0b)),
)

// skipped is (func (export "f") (param i32) (result i32)
// (block (br 0) (drop (i32.const 5))) (i32.const 1)): what follows br is charged
// with the region, although it never runs.
var skipped = wasm(
	sec(secType, functype(tI32, tI32)),
	sec(secFunction, leb(0)),
	sec(secExport, export("f", 0, 0)),
	sec(secCode, code(noLocals(), 0x02, 0x40, 0x0c, 0, 0x41, 5, 0x1a, 0x0b, 0x41, 1, 0x0b)),
)

// testRuntime runs modules as serv will: the features of WebAssembly 2.0
// without SIMD. Its module "env" has take(n), which takes n units off the
// counter of the module that calls it, as a host function of serv will. Code
// that would not end is ended after safety, so that a test fails and does not
// hang: code that wazero compiled cannot be stopped otherwise.
func testRuntime(t testing.TB) wazero.Runtime {
	t.Helper()
	ctx := context.Background()
	config := wazero.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV2 &^ api.CoreFeatureSIMD).WithCloseOnContextDone(true)
	rt := wazero.NewRuntimeWithConfig(ctx, config)
	t.Cleanup(func() { _ = rt.Close(ctx) }) // nothing to do about a failed close in a test
	_, err := rt.NewHostModuleBuilder("env").NewFunctionBuilder().WithFunc(func(_ context.Context, m api.Module, n int64) {
		if g, ok := m.ExportedGlobal(counterName).(api.MutableGlobal); ok {
			g.Set(g.Get() - uint64(n))
		}
	}).Export("take").Instantiate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

// runUnits calls fn of code with the given units, and tells what fn gave and how
// many units it used. Code that is not rewritten uses none.
func runUnits(t testing.TB, rt wazero.Runtime, code []byte, units int64, fn string, args ...uint64) (results []uint64, used int64, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), safety)
	defer cancel()
	compiled, err := rt.CompileModule(ctx, code)
	if err != nil {
		t.Fatalf("compiling: %v", err)
	}
	defer func() { _ = compiled.Close(ctx) }()
	mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		t.Fatalf("instantiating: %v", err)
	}
	defer func() { _ = mod.Close(ctx) }()
	g, metered := mod.ExportedGlobal(counterName).(api.MutableGlobal)
	if metered {
		g.Set(uint64(units))
	}
	results, err = mod.ExportedFunction(fn).Call(ctx, args...)
	if metered {
		used = units - int64(g.Get())
	}
	return results, used, err
}

func mustMeter(t testing.TB, code []byte) []byte {
	t.Helper()
	m, err := meter(code)
	if err != nil {
		t.Fatalf("meter: %v", err)
	}
	return m.code
}

// The same bytes give the same rewrite on every run and every computer: the
// hashes are fixed. When one changes, nodes of the old and the new version
// count the steps of an app differently.
func TestTheRewriteIsAPureFunction(t *testing.T) {
	for _, tc := range []struct {
		name string
		code []byte
		want string
	}{
		{"nothing", nothing, "09e42e409d312e2f8014c753be808a2e996834319536aae85843d98d97e02132"},
		{"forever", forever, "97f1e829da6d4fe80897cc6fb469b52dd843e4c8a9342402c28692ed363f9cf6"},
		{"deep", deep, "55a8a92ce60852053c574db6aa3a07d746158c860aa9632b2ff1adc2e2e0e717"},
		{"sum", sum, "451007c79215494f1f2b12a34a9e449cbc61f4d11fcda23253be9af585514f0d"},
		{"choose", choose, "ccbeb802c5b91c6b42ad65219578debe49795e7ece5dfcdff52f514094585d50"},
		{"either", either, "15e557a392f3365ca7a3c46b8ff46bd93b63ec7bb5002fed823913f90b7b53e4"},
		{"calls", calls, "33aa5e2230ac5f254503ba2e84e536ed9ff626f42cc5a9d802cd37c2d18f23be"},
		{"grows", grows, "cd22cd3972abb051fce4dcd14e45f491ac330d9e9156b9cbd90aa1ef4d6d9210"},
		{"skipped", skipped, "2350bc6bbc0c8a536fa8701f9ebd194f3db2719dd95acb7eac06fe75bc8ddcfc"},
		{"pair", pair, "eaac49016b91320047ee17c29d243a76d774f7e71b34bdb2aff4c3a3383d2b62"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wg sync.WaitGroup
			var outs [4]metered
			var errs [4]error
			for i := range outs {
				wg.Go(func() { outs[i], errs[i] = meter(bytes.Clone(tc.code)) })
			}
			wg.Wait()
			for i := range outs {
				if errs[i] != nil {
					t.Fatal(errs[i])
				}
				if !bytes.Equal(outs[i].code, outs[0].code) {
					t.Fatalf("rewrite %d differs from rewrite 0", i)
				}
			}
			sum := sha256.Sum256(outs[0].code)
			if got := hex.EncodeToString(sum[:]); got != tc.want {
				t.Errorf("hash of the rewrite = %s, want %s", got, tc.want)
			}
		})
	}
}

// Every path through a function is charged before it runs what it pays for,
// and a rewritten module gives what the module as written gives. The units
// are counted by hand from the regions of each module.
func TestEveryPathIsCharged(t *testing.T) {
	rt := testRuntime(t)
	const plenty = 1 << 40
	for _, tc := range []struct {
		name string
		code []byte
		fn   string
		arg  uint64
		want uint64
		used int64
	}{
		// Each region that is charged costs 2 more, for its charge.
		// sum: 3+2 and 9+2 for every turn of the loop, then 3+2 to leave it and 1+2 after.
		{"no turn of a loop", sum, "f", 0, 0, 5 + 3},
		{"ten turns of a loop", sum, "f", 10, 55, 16*10 + 5 + 3},
		// choose: 1 and 4 for br_table, +2, then the region it lands in.
		{"br_table to its first label", choose, "f", 0, 10, 7 + 4},
		{"br_table to its second label", choose, "f", 1, 20, 7 + 4},
		{"br_table to its last label", choose, "f", 2, 30, 7 + 3},
		{"br_table past its labels", choose, "f", 9, 30, 7 + 3},
		// either: 2+2 up to the if, then its arm.
		{"the then arm of an if", either, "f", 1, 1, 4 + 4},
		{"the else arm of an if", either, "f", 0, 5, 4 + 5},
		// calls: a call is 16, an indirect call 32; double is 1+1+4, +2.
		{"a call", calls, "f", 21, 42, 1 + 16 + 2 + 8},
		{"an indirect call", calls, "g", 21, 42, 2 + 32 + 2 + 8},
		{"a call of the host, which takes 100", calls, "h", 0, 7, 1 + 16 + 1 + 2 + 100},
		// grows: 2+2, and 2048 steps for every page asked for.
		{"memory.grow", grows, "f", 1, 1, 4 + 1*unitsPerPage},
		{"memory.grow that fails", grows, "f", 5, 0xffffffff, 4 + 5*unitsPerPage},
		{"memory.fill", grows, "fill", 1000, 0, 5 + 2 + 1000*unitsPerByte},
		{"code after a branch", skipped, "f", 0, 1, 5 + 3},
		// pair: 5 and 2, return being a branch to the end of the body.
		{"return of two results", pair, "f", 5, 5, 5 + 2},
		// exitBy: f is 1+16+2, its call gives 19 with what $g used.
		// br_if 0 that leaves: 1+1+1, +2; one that does not: then 1+1, +2.
		{"br_if that leaves the function", exitBy(0x41, 5, 0x20, 0, 0x0d, 0, 0x1a, 0x41, 6, 0x0b), "f", 1, 5, 19 + 5},
		{"br_if that stays in the function", exitBy(0x41, 5, 0x20, 0, 0x0d, 0, 0x1a, 0x41, 6, 0x0b), "f", 0, 6, 19 + 5 + 4},
		{"br that leaves the function", exitBy(0x41, 7, 0x0c, 0, 0x0b), "f", 0, 7, 19 + 4},
		{"br out of a block that leaves the function", exitBy(0x02, 0x40, 0x41, 7, 0x0c, 1, 0x0b, 0x41, 8, 0x0b), "f", 0, 7, 19 + 4},
		{"br_table that leaves the function", exitBy(0x41, 7, 0x20, 0, 0x0e, 1, 0, 0, 0x0b), "f", 0, 7, 19 + 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, _, wantErr := runUnits(t, rt, tc.code, 0, tc.fn, tc.arg)
			got, used, err := runUnits(t, rt, mustMeter(t, tc.code), plenty, tc.fn, tc.arg)
			if err != nil || wantErr != nil {
				t.Fatalf("errors: rewritten %v, as written %v", err, wantErr)
			}
			if uint32(got[0]) != uint32(want[0]) || uint32(got[0]) != uint32(tc.want) {
				t.Errorf("rewritten gives %d, as written %d, want %d", uint32(got[0]), uint32(want[0]), tc.want)
			}
			if used != tc.used {
				t.Errorf("used %d units, want %d", used, tc.used)
			}
		})
	}
}

// The bits of a NaN that an app can see are those of one NaN, whatever NaN the
// processor or the app made: 0x7ff8000000000000, and 0x7fc00000 for f32. Each
// function gives the bits that went through one way out.
func TestANaNIsStoredOneWay(t *testing.T) {
	f64 := func(bits uint64) []byte { return binary.LittleEndian.AppendUint64([]byte{0x44}, bits) }
	f32 := func(bits uint32) []byte { return binary.LittleEndian.AppendUint32([]byte{0x43}, bits) }
	const (
		nan64   = 0xfff8000000000123 // a NaN with a sign and a payload
		nan32   = 0xffc00123
		minus64 = 0xc004000000000000 // -2.5
	)
	zero := []byte{0x41, 0}
	cases := []struct {
		name string
		body []byte
		want uint64
	}{
		{"f64.store", cat(zero, f64(nan64), []byte{0x39, 3, 0}, zero, []byte{0x29, 3, 0}), 0x7ff8000000000000},
		{"f32.store", cat(zero, f32(nan32), []byte{0x38, 2, 0}, zero, []byte{0x35, 2, 0}), 0x7fc00000},
		{"f64.store of 0/0", cat(zero, f64(0), f64(0), []byte{0xa3, 0x39, 3, 0}, zero, []byte{0x29, 3, 0}), 0x7ff8000000000000},
		{"i64.reinterpret_f64", cat(f64(nan64), []byte{0xbd}), 0x7ff8000000000000},
		{"i32.reinterpret_f32", cat(f32(nan32), []byte{0xbc, 0xad}), 0x7fc00000},
		{"the sign of f64.copysign", cat(f64(0x3ff0000000000000), f64(nan64), []byte{0xa6, 0xbd}), 0x3ff0000000000000},
		{"the sign of f32.copysign", cat(f32(0x3f800000), f32(nan32), []byte{0x98, 0xbc, 0xad}), 0x3f800000},
		{"a number that is not a NaN", cat(zero, f64(minus64), []byte{0x39, 3, 0}, zero, []byte{0x29, 3, 0}), minus64},
	}
	funcs, exports, codes := make([][]byte, len(cases)), make([][]byte, len(cases)), make([][]byte, len(cases))
	for i, c := range cases {
		funcs[i], exports[i] = leb(0), export(c.name, 0, uint64(i))
		codes[i] = code(noLocals(), append(c.body, 0x0b)...)
	}
	module := mustMeter(t, wasm(sec(secType, functype("", tI64)), sec(secFunction, funcs...), memory1,
		sec(secExport, exports...), sec(secCode, codes...)))
	rt := testRuntime(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _, err := runUnits(t, rt, module, 1<<40, c.name)
			if err != nil {
				t.Fatal(err)
			}
			if got[0] != c.want {
				t.Errorf("the bits are %#x, want %#x", got[0], c.want)
			}
		})
	}
}

// Code that would run for ever stops when its units run out, in the region
// that has no units left, and leaves the counter below zero.
func TestALoopEndsWhenItsUnitsRunOut(t *testing.T) {
	rt := testRuntime(t)
	_, used, err := runUnits(t, rt, mustMeter(t, forever), 1000, "serv_call")
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Errorf("ended with %v", err)
	}
	if used != 1002 {
		t.Errorf("used %d units, want 1002: 1+2 for each of 333 turns, and the 3 that are missing", used)
	}
}

// Work whose size is an operand is charged before it is done.
func TestMemoryGrowsOnlyWhenPaidFor(t *testing.T) {
	rt := testRuntime(t)
	ctx := context.Background()
	compiled, err := rt.CompileModule(ctx, mustMeter(t, grows))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = compiled.Close(ctx) }()
	mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mod.Close(ctx) }()
	counter, ok := mod.ExportedGlobal(counterName).(api.MutableGlobal)
	if !ok {
		t.Fatal("the rewrite has no counter")
	}
	counter.Set(unitsPerPage)
	if _, err := mod.ExportedFunction("f").Call(ctx, 1); err == nil {
		t.Fatal("a page was grown with the units of less than a page")
	}
	if pages, _ := mod.Memory().Grow(0); pages != 1 {
		t.Errorf("memory has %d pages after the stop, want 1", pages)
	}
	if left := int64(counter.Get()); left >= 0 {
		t.Errorf("the counter is %d after the stop, want it below zero", left)
	}
}

// What an instance starts with costs what the same costs a Linux program: a
// call, a step for every 16 bytes of data and of table entries of 8 bytes,
// and 2048 steps for every page of memory.
func TestWhatAnInstanceStartsWithIsCharged(t *testing.T) {
	for _, tc := range []struct {
		name string
		code []byte
		want uint64
	}{
		{"nothing", nothing, 50 + 1*2048},
		{"no memory", sum, 50},
		{"memory, data and a table", wasm(
			sec(secTable, []byte{funcref, 0, 10}, []byte{externref, 0, 6}),
			sec(secMemory, []byte{1, 3, 5}),
			sec(secData, cat(leb(1), str(strings.Repeat("x", 100))), cat(leb(0), []byte{0x41, 0, 0x0b}, str("yz")))),
			50 + 102/16 + 3*2048 + 16*8/16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := meter(tc.code)
			if err != nil {
				t.Fatal(err)
			}
			if m.start != tc.want {
				t.Errorf("starts for %d steps, want %d", m.start, tc.want)
			}
		})
	}
}

// An app cannot read, write or name the counter, nor run code that serv has
// not rewritten. Each module here is refused, with the reason.
func TestAnAppCannotNameTheCounter(t *testing.T) {
	voidType := sec(secType, functype("", ""))
	oneFunc := sec(secFunction, leb(0))
	body := func(b ...byte) []byte { return sec(secCode, code(noLocals(), b...)) }
	for _, tc := range []struct {
		name string
		code []byte
		why  string
	}{
		{"the counter as a local", wasm(sec(secType, functype(tI32, "")), oneFunc, body(0x20, 1, 0x1a, 0x0b)),
			"local 1 of 1"},
		{"the scratch local", wasm(sec(secType, functype(tI32, "")), oneFunc, body(0x41, 0, 0x21, 2, 0x0b)),
			"local 2 of 1"},
		{"the counter as a global", wasm(voidType, oneFunc, body(0x23, 0, 0x1a, 0x0b)),
			"global 0 of 0"},
		{"a write of the counter", wasm(voidType, oneFunc, body(0x42, 0, 0x24, 0, 0x0b)),
			"global 0 of 0"},
		{"a global after the app's own", wasm(voidType, oneFunc,
			sec(secGlobal, cat([]byte{i32, 1}, []byte{0x41, 0, 0x0b})), body(0x23, 1, 0x1a, 0x0b)),
			"global 1 of 1"},
		{"an export with the counter's name", wasm(voidType, oneFunc, sec(secExport, export(counterName, 0, 0)), body(0x0b)),
			"names that start with"},
		{"an export of serv's other names", wasm(voidType, oneFunc, sec(secExport, export("serv:depth", 0, 0)), body(0x0b)),
			"names that start with"},
		{"an export of the counter's index", wasm(voidType, oneFunc, sec(secExport, export("units", 3, 0)), body(0x0b)),
			"index 0 of 0"},
		{"a global that starts from the counter", wasm(voidType, oneFunc,
			sec(secGlobal, cat([]byte{i64, 1}, []byte{0x23, 0, 0x0b})), body(0x0b)),
			"global 0 of 0"},
		{"data put where the counter says", wasm(voidType, oneFunc, memory1, body(0x0b),
			sec(secData, cat(leb(0), []byte{0x23, 0, 0x0b}, str("x")))),
			"global 0 of 0"},
		{"elements put where the counter says", wasm(voidType, oneFunc, sec(secTable, []byte{funcref, 0, 1}),
			sec(secElement, cat(leb(0), []byte{0x23, 0, 0x0b}, vec(leb(0)))), body(0x0b)),
			"global 0 of 0"},
		{"an element of a function not there", wasm(voidType, oneFunc, sec(secTable, []byte{funcref, 0, 1}),
			sec(secElement, cat(leb(0), []byte{0x41, 0, 0x0b}, vec(leb(1)))), body(0x0b)),
			"function 1 of 1"},
		{"a call of a function not there", wasm(voidType, oneFunc, body(0x10, 1, 0x0b)),
			"function 1 of 1"},
		{"ref.func of a function not there", wasm(voidType, oneFunc, body(0xd2, 1, 0x1a, 0x0b)),
			"function 1 of 1"},
		{"a table not there", wasm(voidType, oneFunc, body(0x41, 0, 0x25, 0, 0x1a, 0x0b)),
			"table 0 of 0"},
		{"a start function", wasm(voidType, oneFunc, raw(secStart, leb(0)), body(0x0b)),
			"a start function"},
		{"an imported global", wasm(voidType, sec(secImport, cat(str("env"), str("g"), []byte{3, i64, 1}))),
			"an import other than a function"},
		{"an imported memory", wasm(voidType, sec(secImport, cat(str("env"), str("m"), []byte{2, 0, 1}))),
			"an import other than a function"},
		{"an imported table", wasm(voidType, sec(secImport, cat(str("env"), str("t"), []byte{1, funcref, 0, 1}))),
			"an import other than a function"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := meter(tc.code)
			if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Errorf("meter gave %v, want an error with %q", err, tc.why)
			}
		})
	}
}

// What an app keeps in a custom section stays there, byte for byte, and names
// nothing: the rewrite exports the app's functions and serv's counter.
func TestACustomSectionNamesNothing(t *testing.T) {
	custom := raw(secCustom, cat(str(counterName), []byte{1, 2, 3}))
	out := mustMeter(t, append(bytes.Clone(sum), custom...))
	if !bytes.HasSuffix(out, custom) {
		t.Error("the custom section is not kept as it was")
	}
	rt := testRuntime(t)
	ctx := context.Background()
	mod, err := rt.Instantiate(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mod.Close(ctx) }()
	var names []string
	for name := range mod.ExportedFunctionDefinitions() {
		names = append(names, name)
	}
	if len(names) != 1 || names[0] != "f" {
		t.Errorf("functions exported: %v, want f", names)
	}
	if _, ok := mod.ExportedGlobal(counterName).(api.MutableGlobal); !ok {
		t.Error("the counter is not exported")
	}
}

// kind is what the rewrite does with an opcode: counts it with a weight, and
// for some a price for every unit of its operand, or refuses it.
type kind struct {
	weight uint64
	per    uint64
	refuse string // a part of the reason it is refused
	ctl    bool   // a branch or a block: TestEveryPathIsCharged counts it
}

// opcodes is what the standard says each byte is, and the weight it has:
// those the design gave, and those BenchmarkPrice found. Bytes not in it are
// no instruction.
func opcodes() map[byte]kind {
	plain := kind{weight: 1}
	k := map[byte]kind{
		0x00: plain, 0x01: plain,
		0x02: {ctl: true}, 0x03: {ctl: true}, 0x04: {ctl: true}, 0x05: {ctl: true},
		0x06: {refuse: "exceptions"}, 0x07: {refuse: "exceptions"}, 0x08: {refuse: "exceptions"},
		0x09: {refuse: "exceptions"}, 0x0a: {refuse: "exceptions"},
		0x0b: {ctl: true}, 0x0c: {ctl: true}, 0x0d: {ctl: true}, 0x0e: {ctl: true}, 0x0f: {ctl: true},
		0x10: {weight: 16}, 0x11: {weight: 32},
		0x12: {refuse: "tail calls"}, 0x13: {refuse: "tail calls"},
		0x14: {refuse: "typed function references"}, 0x15: {refuse: "tail calls"},
		0x18: {refuse: "exceptions"}, 0x19: {refuse: "exceptions"},
		0x1a: plain, 0x1b: plain, 0x1c: plain,
		0x1f: {refuse: "exceptions"},
		0x3f: plain, 0x40: {weight: 1, per: 65536 / 4096 * 128 * 64},
		0xd0: plain, 0xd1: plain, 0xd2: plain,
		0xd3: {refuse: "typed function references"}, 0xd4: {refuse: "typed function references"},
		0xd5: {refuse: "typed function references"}, 0xd6: {refuse: "typed function references"},
		0xfb: {refuse: "GC"}, 0xfd: {refuse: "SIMD"}, 0xfe: {refuse: "threads"},
	}
	set := func(from, to byte, w uint64) {
		for op := int(from); op <= int(to); op++ {
			k[byte(op)] = kind{weight: w}
		}
	}
	set(0x20, 0x26, 1)  // locals, globals, table.get and table.set
	set(0x28, 0x3e, 1)  // loads and stores
	set(0x41, 0xc4, 1)  // constants and numbers, then the ones that weigh more:
	set(0x5b, 0x66, 8)  // comparisons of floats
	set(0x67, 0x68, 2)  // i32.clz, ctz
	set(0x69, 0x69, 32) // i32.popcnt
	set(0x6c, 0x6c, 4)  // i32.mul
	set(0x6d, 0x70, 32) // i32.div and rem
	set(0x79, 0x7a, 2)  // i64.clz, ctz
	set(0x7b, 0x7b, 32) // i64.popcnt
	set(0x7e, 0x7e, 4)  // i64.mul
	set(0x7f, 0x82, 32) // i64.div and rem
	set(0x8b, 0xa6, 8)  // arithmetic of floats
	for _, op := range []byte{0x91, 0x95, 0x9f, 0xa3} {
		k[op] = kind{weight: 64} // sqrt and div
	}
	set(0xa8, 0xab, 64) // trunc of floats to i32
	set(0xae, 0xb1, 64) // to i64
	set(0xb2, 0xbf, 16) // conversions and reinterpret
	// Where a float may be seen, a comparison more for its NaN: f32.store,
	// f64.store, the copysigns and the reinterprets of a float.
	k[0x38], k[0x39] = kind{weight: 1 + 8}, kind{weight: 1 + 8}
	k[0x98], k[0xa6] = kind{weight: 8 + 8}, kind{weight: 8 + 8}
	k[0xbc], k[0xbd] = kind{weight: 16 + 8}, kind{weight: 16 + 8}
	return k
}

// misc is the same for the instructions of prefix 0xfc.
func misc() map[byte]kind {
	k := map[byte]kind{}
	for op := range byte(8) { // saturating float to integer
		k[op] = kind{weight: 16}
	}
	perByte, perEntry := uint64(64/16), uint64(8*64/16)
	k[8] = kind{weight: 1, per: perByte}   // memory.init
	k[9] = kind{weight: 1}                 // data.drop
	k[10] = kind{weight: 1, per: perByte}  // memory.copy
	k[11] = kind{weight: 1, per: perByte}  // memory.fill
	k[12] = kind{weight: 1, per: perEntry} // table.init
	k[13] = kind{weight: 1}                // elem.drop
	k[14] = kind{weight: 1, per: perEntry} // table.copy
	k[15] = kind{weight: 1, per: perEntry} // table.grow
	k[16] = kind{weight: 1}                // table.size
	k[17] = kind{weight: 1, per: perEntry} // table.fill
	return k
}

// immediates gives an instruction the bytes that follow it, each index 0.
func immediates(op byte) []byte {
	switch {
	case op == 0x02 || op == 0x03 || op == 0x04:
		return []byte{0x40}
	case op == 0x0c || op == 0x0d || op == 0x10 || (op >= 0x20 && op <= 0x26) || op == 0xd2:
		return []byte{0}
	case op == 0x11:
		return []byte{0, 0}
	case op == 0x1c:
		return []byte{1, i32}
	case op >= 0x28 && op <= 0x3e:
		return []byte{0, 0}
	case op == 0x3f || op == 0x40 || op == 0x41 || op == 0x42:
		return []byte{0}
	case op == 0x43:
		return make([]byte, 4)
	case op == 0x44:
		return make([]byte, 8)
	case op == 0xd0:
		return []byte{funcref}
	}
	return nil
}

// controlBody is a body in which a branch or a block is valid.
func controlBody(op byte) []byte {
	switch op {
	case 0x02, 0x03:
		return []byte{op, 0x40, 0x0b, 0x0b}
	case 0x04:
		return []byte{0x41, 0, 0x04, 0x40, 0x0b, 0x0b}
	case 0x05:
		return []byte{0x41, 0, 0x04, 0x40, 0x05, 0x0b, 0x0b}
	case 0x0c:
		return []byte{0x0c, 0, 0x0b}
	case 0x0d:
		return []byte{0x41, 0, 0x0d, 0, 0x0b}
	case 0x0e:
		return []byte{0x41, 0, 0x0e, 1, 0, 0, 0x0b}
	case 0x0f:
		return []byte{0x0f, 0x0b}
	}
	return []byte{0x0b} // end
}

func miscImmediates(op byte) []byte {
	switch op {
	case 8:
		return []byte{0, 0}
	case 9, 11, 13, 15, 16, 17:
		return []byte{0}
	case 10, 12, 14:
		return []byte{0, 0}
	}
	return nil
}

// world is a module with one of everything an instruction may name, and the
// body given: a function of no parameters and one local, so that the counter
// is local 1.
func world(body []byte) []byte {
	return wasm(
		sec(secType, functype("", "")),
		sec(secFunction, leb(0)),
		sec(secTable, []byte{funcref, 0, 1}),
		memory1,
		sec(secGlobal, cat([]byte{i32, 1}, []byte{0x41, 0, 0x0b})),
		sec(secElement, cat(leb(1), []byte{0}, vec(leb(0)))),
		raw(secDataCount, leb(1)),
		sec(secCode, cat(leb(uint64(len(body)+3)), vec(cat(leb(1), []byte{i32})), body)),
		sec(secData, cat(leb(1), str("x"))),
	)
}

// charges reads the weights the rewrite of world charges: the first i64.const
// after a local.get of the counter, less the 2 of the charge itself, and the
// one after i64.extend_i32_u.
func charges(t *testing.T, out []byte) (weight, per uint64) {
	t.Helper()
	at := bytes.Index(out, []byte{0x20, 1, 0x42})
	if at < 0 {
		return 0, 0
	}
	weight = sleb(out[at+3:]) - 2
	if at := bytes.Index(out, []byte{0xad, 0x42}); at >= 0 {
		per = sleb(out[at+2:])
	}
	return weight, per
}

func sleb(b []byte) uint64 {
	var v uint64
	for i, c := range b {
		v |= uint64(c&0x7f) << (7 * i)
		if c&0x80 == 0 {
			if c&0x40 != 0 {
				v |= ^uint64(0) << (7 * (i + 1))
			}
			return v
		}
	}
	return v
}

// Every opcode the rewrite takes has a weight, and every other one is refused
// with a reason: none passes uncounted.
func TestEveryOpcodeIsCounted(t *testing.T) {
	check := func(t *testing.T, want kind, known bool, body []byte) {
		t.Helper()
		m, err := meter(world(body))
		switch {
		case !known:
			if err == nil || !strings.Contains(err.Error(), "not a valid") && !strings.Contains(err.Error(), "does not count") {
				t.Errorf("an opcode that is not one: %v", err)
			}
		case want.refuse != "":
			if err == nil || !strings.Contains(err.Error(), "does not count") || !strings.Contains(err.Error(), want.refuse) {
				t.Errorf("gave %v, want it refused for %s", err, want.refuse)
			}
		case want.ctl:
			if err != nil {
				t.Errorf("a branch or a block: %v", err)
			}
		case err != nil:
			t.Errorf("refused: %v", err)
		default:
			weight, per := charges(t, m.code)
			if weight != want.weight || per != want.per {
				t.Errorf("charged %d and %d for each unit of the operand, want %d and %d", weight, per, want.weight, want.per)
			}
		}
	}
	ops := opcodes()
	for op := range 256 {
		want, known := ops[byte(op)]
		if byte(op) == 0xfc {
			continue
		}
		body := cat([]byte{byte(op)}, immediates(byte(op)), []byte{0x0b})
		if want.ctl {
			body = controlBody(byte(op))
		}
		t.Run(hex.EncodeToString([]byte{byte(op)}), func(t *testing.T) { check(t, want, known, body) })
	}
	miscs := misc()
	for op := range 256 {
		want, known := miscs[byte(op)]
		code := leb(uint64(op))
		t.Run("fc"+hex.EncodeToString(code), func(t *testing.T) {
			if !known {
				want, known = kind{refuse: "0xfc"}, true
			}
			check(t, want, known, cat([]byte{0xfc}, code, miscImmediates(byte(op)), []byte{0x0b}))
		})
	}
}

// What the rewrite takes is bounded: the size of the code, how deep blocks
// nest, the locals of a function, the entries of a table and the types.
func TestTheRewriteIsBounded(t *testing.T) {
	voidType := sec(secType, functype("", ""))
	oneFunc := sec(secFunction, leb(0))
	nest := func(depth int) []byte {
		b := bytes.Repeat([]byte{0x02, 0x40}, depth)
		b = append(b, bytes.Repeat([]byte{0x0b}, depth+1)...)
		return wasm(voidType, oneFunc, sec(secCode, code(noLocals(), b...)))
	}
	types := make([][]byte, maxTypes+1)
	for i := range types {
		types[i] = functype("", "")
	}
	for _, tc := range []struct {
		name string
		code []byte
		why  string // empty: accepted
	}{
		{"code above the limit", make([]byte, maxCode+1), "above the limit"},
		{"blocks as deep as they may nest", nest(maxDepth), ""},
		{"blocks deeper", nest(maxDepth + 1), "nest deeper than"},
		{"many locals", wasm(voidType, oneFunc, sec(secCode, code(vec(cat(leb(maxLocals+1), []byte{i32})), 0x0b))),
			"parameters and locals"},
		{"locals that add up to many", wasm(voidType, oneFunc, sec(secCode, code(vec(
			cat(leb(1<<32-1), []byte{i32}), cat(leb(1<<32-1), []byte{i32})), 0x0b))),
			"parameters and locals"},
		{"a large table", wasm(sec(secTable, []byte{funcref, 0, 0x81, 0x80, 0x04})), "a table with 65537 entries"},
		{"too many types", wasm(sec(secType, types...)), "1025 function types"},
		{"a type of many values", wasm(sec(secType, functype(strings.Repeat(tI32, 100), strings.Repeat(tI64, 29)))),
			"a type of 129 parameters and results"},
		{"a type of as many values as it may have", wasm(sec(secType, functype(strings.Repeat(tI32, 100), strings.Repeat(tI64, 28)))), ""},
		{"a br_table longer than its code", wasm(voidType, oneFunc, sec(secCode, code(noLocals(), 0x41, 0, 0x0e, 0xff, 0xff, 0x03, 0x0b))),
			"br_table with"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := meter(tc.code)
			if tc.why == "" && err != nil || tc.why != "" && (err == nil || !strings.Contains(err.Error(), tc.why)) {
				t.Errorf("meter gave %v, want %q", err, tc.why)
			}
		})
	}
}

// A table may grow only to the limit, also when it says it may grow further:
// table.grow then answers -1, as the standard lets it.
func TestATableGrowsToTheLimitOnly(t *testing.T) {
	rt := testRuntime(t)
	for name, table := range map[string][]byte{
		"no maximum":                {funcref, 0, 1},
		"a maximum above the limit": {funcref, 1, 1, 0x80, 0x80, 0x08},
	} {
		t.Run(name, func(t *testing.T) {
			// (table 1 funcref) (func (export "f") (param i32) (result i32)
			// (table.grow (ref.null func) (local.get 0)))
			code := mustMeter(t, wasm(
				sec(secType, functype(tI32, tI32)),
				sec(secFunction, leb(0)),
				sec(secTable, table),
				sec(secExport, export("f", 0, 0)),
				sec(secCode, code(noLocals(), 0xd0, funcref, 0x20, 0, 0xfc, 15, 0, 0x0b)),
			))
			got, _, err := runUnits(t, rt, code, 1<<40, "f", maxTable)
			if err != nil || int32(got[0]) != -1 {
				t.Errorf("growing past the limit gave %v, %v; want -1", got, err)
			}
			got, _, err = runUnits(t, rt, code, 1<<40, "f", maxTable-1)
			if err != nil || got[0] != 1 {
				t.Errorf("growing to the limit gave %v, %v; want 1", got, err)
			}
		})
	}
}

// The Go apps of examples are rewritten, compile, and answer as they did, and
// their compile counts at most half of what code of their size may
// (compileLimit). The test logs their types, sizes, compile times, compile
// work and the steps of a request.
func TestTheExamplesAreRewritten(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the examples")
	}
	for _, tc := range []struct {
		example, request, want string
		store                  state.Store
	}{
		{"guestbook", "GET /count\n", "200 text/plain; charset=utf-8\n0", memStore{}},
		{"files", "GET /files\n", "200 text/plain; charset=utf-8\n", state.Scratch(nil, 0)},
		{"notes", "POST /notes\nfirst", "201 application/json\n{\"changes\":1,\"last_insert_rowid\":1}", state.Scratch(sqldb.Engine{}, 0)},
	} {
		t.Run(tc.example, func(t *testing.T) {
			code := buildGo(t, "../../examples/"+tc.example)
			m, err := meter(code)
			if err != nil {
				t.Fatal(err)
			}
			r := newTestRuntime(t)
			rt, err := newEngine(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt.Close(context.Background()) })
			compile := func(code []byte) time.Duration {
				start := time.Now()
				c, err := rt.CompileModule(context.Background(), code)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close(context.Background()) })
				return time.Since(start)
			}
			plainTime, countedTime := compile(code), compile(m.code)
			t.Logf("%d types; %d bytes, %d rewritten (%.2f times); compiled in %v, rewritten in %v; %d units of compile work, %.0f for each byte",
				m.types, len(code), len(m.code), float64(len(m.code))/float64(len(code)), plainTime, countedTime, m.work, float64(m.work)/float64(len(code)))
			if limit := compileLimit(len(code)); 2*m.work > limit {
				t.Errorf("%d units of compile work: more than half of the limit of %d", m.work, limit)
			}
			if err := r.Migrate(sha256.Sum256(code), code, 0, tc.store); err != nil { // notes has a step
				t.Fatal(err)
			}
			out, used, err := r.run(sha256.Sum256(code), code, state.Request{Payload: []byte(tc.request)}, tc.store)
			if err != nil || string(out) != tc.want {
				t.Errorf("answered %q, %v; want %q", out, err, tc.want)
			}
			t.Logf("start and first answer: %d steps", used/unitsPerStep)
		})
	}
}

// buildGo builds the Go package in dir as an app of WebAssembly.
func buildGo(t *testing.T, dir string) []byte {
	t.Helper()
	out := t.TempDir() + "/app.wasm"
	cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", out, dir)
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", dir, err, msg)
	}
	code, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

type memStore map[string][]byte

func (s memStore) Get(key string) ([]byte, bool) {
	v, ok := s[key]
	return v, ok
}

func (s memStore) Set(key string, value []byte) error {
	s[key] = value
	return nil
}

func (s memStore) Del(key string) error {
	delete(s, key)
	return nil
}

// A module the rewrite takes stays valid, one that wazero refuses stays
// refused, and no input makes the rewrite panic or differ from itself.
func FuzzRewrite(f *testing.F) {
	for _, code := range [][]byte{nothing, forever, deep, sum, choose, either, calls, grows, skipped, pair, world([]byte{0x0b})} {
		f.Add(code)
	}
	rt := testRuntime(f)
	ctx := context.Background()
	f.Fuzz(func(t *testing.T, code []byte) {
		m, err := meter(code)
		if err != nil {
			if m.code != nil {
				t.Fatal("a refused module has a rewrite")
			}
			return
		}
		again, _ := meter(code)
		if !bytes.Equal(m.code, again.code) {
			t.Fatal("two rewrites of the same code differ")
		}
		original, errOriginal := rt.CompileModule(ctx, code)
		rewritten, errRewritten := rt.CompileModule(ctx, m.code)
		for _, c := range []wazero.CompiledModule{original, rewritten} {
			if c != nil {
				_ = c.Close(ctx)
			}
		}
		switch {
		case errOriginal == nil && errRewritten != nil:
			t.Fatalf("a valid module is invalid once rewritten: %v", errRewritten)
		case errOriginal != nil && errRewritten == nil:
			t.Fatalf("an invalid module is valid once rewritten: %v", errOriginal)
		}
	})
}

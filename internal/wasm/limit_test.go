package wasm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	logchain "github.com/sgnd/serv/internal/chain" // chain is a helper of price_test.go
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// forever is (module (memory (export "memory") 1) (func (export "serv_call") (loop (br 0)))).
var forever = []byte("\x00asm\x01\x00\x00\x00" + // version 1
	"\x01\x04\x01\x60\x00\x00" + // a type: nothing to nothing
	"\x03\x02\x01\x00" +
	"\x05\x03\x01\x00\x01" +
	"\x07\x16\x02\x06memory\x02\x00\x09serv_call\x00\x00" +
	"\x0a\x09\x01\x07\x00\x03\x40\x0c\x00\x0b\x0b")

// deep is an app whose function calls itself 2,500,000 times:
//
//	(func (export "serv_call") (call 1 (i32.const 2500000)))
//	(func (param i32) (loop (br_if 0 (i32.const 0)))
//	  (if (i32.eqz (local.get 0)) (then (return)))
//	  (call 1 (i32.sub (local.get 0) (i32.const 1))) (drop (local.get 0)))
var deep = []byte("\x00asm\x01\x00\x00\x00" +
	"\x01\x08\x02\x60\x00\x00\x60\x01\x7f\x00" +
	"\x03\x03\x02\x00\x01" +
	"\x05\x03\x01\x00\x01" +
	"\x07\x16\x02\x06memory\x02\x00\x09serv_call\x00\x00" +
	"\x0a\x26\x02" +
	"\x09\x00\x41\xa0\xcb\x98\x01\x10\x01\x0b" +
	"\x1a\x00\x03\x40\x41\x00\x0d\x00\x0b\x20\x00\x45\x04\x40\x0f\x0b\x20\x00\x41\x01\x6b\x10\x01\x20\x00\x1a\x0b")

// i32c and i64c are i32.const and i64.const.
func i32c(v int64) []byte { return appendS64([]byte{0x41}, v) }
func i64c(v int64) []byte { return appendS64([]byte{0x42}, v) }

// imported is a function an app imports, its parameters and results given as
// for functype.
type imported struct{ module, name, params, results string }

// app is a module that imports the functions given, in that order, so that
// the first is function 0, has a page of memory that starts with data, and
// runs body as serv_call.
func app(imports []imported, data []byte, body ...byte) []byte {
	types := [][]byte{functype("", "")}
	var imps [][]byte
	for i, f := range imports {
		types = append(types, functype(f.params, f.results))
		imps = append(imps, cat(str(f.module), str(f.name), []byte{0}, leb(uint64(i+1))))
	}
	return wasm(
		sec(secType, types...),
		sec(secImport, imps...),
		sec(secFunction, leb(0)),
		memory1,
		sec(secExport, export("memory", 2, 0), export("serv_call", 0, uint64(len(imports)))),
		sec(secCode, code(noLocals(), append(body, 0x0b)...)),
		sec(secData, cat(leb(0), []byte{0x41, 0, 0x0b}, str(string(data)))),
	)
}

// runUsed runs code for req, and tells the units it used.
func runUsed(t *testing.T, r *Runtime, code []byte, req state.Request, store state.Store) ([]byte, int64, error) {
	t.Helper()
	return r.run(sha256.Sum256(code), code, req, store)
}

// deepTo calls a function n+1 deep: serv_call calls f(n), f(k) calls f(k-1)
// while k is not 0.
//
//	(func (export "serv_call") (call $f (i32.const n)))
//	(func $f (param i32) (if (local.get 0) (then (call $f (i32.sub (local.get 0) (i32.const 1))))))
func deepTo(n int64) []byte {
	return wasm(
		sec(secType, functype("", ""), functype(tI32, "")),
		sec(secFunction, leb(0), leb(1)),
		memory1,
		sec(secExport, export("memory", 2, 0), export("serv_call", 0, 0)),
		sec(secCode,
			code(noLocals(), cat(i32c(n), []byte{0x10, 1, 0x0b})...),
			code(noLocals(), 0x20, 0, 0x04, 0x40, 0x20, 0, 0x41, 1, 0x6b, 0x10, 1, 0x0b, 0x0b)),
	)
}

// How deep an app may call is a count of frame weights, the same for an entry
// and a question and on every processor. A frame weighs 64 bytes, 16 for each
// of its first 64 values, and 8 for each value and for each parameter and
// result of its largest call. Its values: 24 for the variables of the
// rewrite and memory, its entry and its way out; its parameters, locals and
// globals; 1 for each instruction with a result; 4 for each region charged; a
// call 4 for what wazero loads again after it (memory, the counter and the
// depth) and 1 for the counter; and where paths meet, each variable written
// in a block, once a block.
//
// serv_call (i32.const, call, end): 24, 1 for the constant, 5 for the call, 4
// for its region, 1 and 4 written in the block of the body: 39 values, 64 +
// 16*39 + 8*(39+1) = 1008 bytes. f: 24 and its parameter, 1 for the constant
// and 1 for i32.sub, 5 for the call, 4 for each of 2 regions, and written in
// the block of the body 1, in the if 1 and 4 in both: 50 values, 64 + 16*50 +
// 8*(50+1) = 1272 bytes. 1008 + 26,378 frames of f fit in 32 MiB, one more
// does not.
func TestDepthIsACount(t *testing.T) {
	r := newTestRuntime(t)
	for _, query := range []bool{false, true} {
		req := state.Request{Query: query}
		if _, err := r.Run([32]byte{1}, deepTo(26_377), req, memStore{}); err != nil {
			t.Errorf("as deep as it may (a question: %v): %v", query, err)
		}
		_, err := r.Run([32]byte{2}, deepTo(26_378), req, memStore{})
		if err == nil || err.Error() != "the app calls deeper than it may" {
			t.Errorf("a frame deeper (a question: %v): %v", query, err)
		}
		if _, err := r.Run([32]byte{3}, deep, req, memStore{}); err == nil || err.Error() != "the app calls deeper than it may" {
			t.Errorf("2,500,000 deep (a question: %v): %v", query, err)
		}
	}
}

// A runtime is made only on a processor wazero's compiler runs on: amd64 with
// SSE4.1, and arm64. Elsewhere wazero would take its interpreter, which stops
// calls at another depth, or the compiled code would stop the node.
func TestOnlyProcessorsOfTheCompilerRunApps(t *testing.T) {
	for _, tc := range []struct {
		arch  string
		sse41 bool
		want  string // empty: it runs apps
	}{
		{"arm64", false, ""},
		{"amd64", true, ""},
		{"amd64", false, "WebAssembly apps need SSE4.1 on amd64"},
		{"riscv64", false, "WebAssembly apps run on amd64 and arm64 only, not on riscv64"},
	} {
		err := processorError(tc.arch, tc.sse41)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("%s, SSE4.1 %v: %v, want %q", tc.arch, tc.sse41, err, tc.want)
		}
	}
}

// stackType is the type of the blocks of stackValues: 128 i64 in, none out.
var stackType = functype(strings.Repeat(tI64, 128), "")

// recursive is a module whose serv_call calls f(0). f(n) has the given i64
// locals after n, calls f(n+1) first, and then would run body, which may call
// g, a function that does nothing. So f calls itself for ever, with the
// frame that body makes it need. Type 3 is stackType.
func recursive(locals int, body []byte) []byte {
	return shapeModule(locals, cat([]byte{0x20, 0, 0x42, 1, 0x7c, 0x10, 1}, body))
}

// bounded is recursive, but f(n) calls f(n-1), and returns at 0. serv_call is
// not there; f is exported.
func bounded(locals int, body []byte) []byte {
	return shapeModule(locals, cat([]byte{0x20, 0, 0x50, 0x0d, 0, 0x20, 0, 0x42, 1, 0x7d, 0x10, 1}, body))
}

func shapeModule(locals int, body []byte) []byte {
	return wasm(
		sec(secType, functype("", ""), functype(tI64, ""), functype("", ""), stackType),
		sec(secFunction, leb(0), leb(1), leb(0)),
		memory1,
		sec(secExport, export("serv_call", 0, 0), export("f", 0, 1)),
		sec(secCode,
			code(noLocals(), 0x42, 0, 0x10, 1, 0x0b),
			code(vec(cat(leb(uint64(locals)), []byte{i64})), append(body, 0x0b)...),
			code(noLocals(), 0x0b)),
	)
}

func localGet(i int) []byte { return cat([]byte{0x20}, leb(uint64(i))) }
func localSet(i int) []byte { return cat([]byte{0x21}, leb(uint64(i))) }

// bump adds one to locals 1 to n.
func bump(n int) []byte {
	var b []byte
	for i := 1; i <= n; i++ {
		b = cat(b, localGet(i), []byte{0x42, 1, 0x7c}, localSet(i))
	}
	return b
}

// sumAll reads locals 1 to n after a call of g, and drops their sum.
func sumAll(n int) []byte {
	b := cat([]byte{0x10, 2}, localGet(1))
	for i := 2; i <= n; i++ {
		b = cat(b, localGet(i), []byte{0x7c})
	}
	return append(b, 0x1a)
}

// loopNest is k nested loops, each of which calls g and turns again while n
// is -1; the innermost adds one to each of the locals.
func loopNest(k, locals int) shape {
	b := bytes.Repeat([]byte{0x03, 0x40, 0x10, 2}, k)
	b = append(b, bump(locals)...)
	for range k {
		b = cat(b, localGet(0), []byte{0x42, 0x7f, 0x51, 0x0d, 0, 0x0b})
	}
	return shape{locals, b}
}

// merges is k ifs one after the other, each of which sets every local in
// both arms, and then a call and a read of every local.
func merges(k, locals int) shape {
	var b []byte
	for range k {
		b = cat(b, localGet(0), []byte{0x50, 0x04, 0x40})
		for i := 1; i <= locals; i++ {
			b = cat(b, localGet(0), localSet(i))
		}
		b = append(b, 0x05)
		b = append(b, bump(locals)...)
		b = append(b, 0x0b)
	}
	return shape{locals, append(b, sumAll(locals)...)}
}

// branches is k nested blocks that a br_table leaves to any of them, each
// followed by a change of every local, and then a call and a read of every
// local.
func branches(k, locals int) shape {
	b := bytes.Repeat([]byte{0x02, 0x40}, k)
	b = cat(b, localGet(0), []byte{0xa7, 0x0e}, leb(uint64(k-1)))
	for i := range k {
		b = append(b, leb(uint64(i))...)
	}
	for range k {
		b = cat(b, []byte{0x0b}, bump(locals))
	}
	return shape{locals, append(b, sumAll(locals)...)}
}

// stacked has many locals, and many values on its stack across the call.
func stacked(locals, values int) shape {
	var b []byte
	for i := 1; i <= locals; i++ {
		b = cat(b, localGet(0), i64c(int64(i)), []byte{0x7c}, localSet(i))
	}
	for i := 1; i <= values; i++ {
		b = append(b, localGet(i)...)
	}
	b = append(b, 0x10, 2)
	b = append(b, bytes.Repeat([]byte{0x7c}, values-1)...)
	return shape{locals, append(append(b, 0x1a), sumAll(locals)...)}
}

// stackValues puts 128 values on the stack into a block and k nested loops,
// each of which takes them: the innermost leaves by the block, or would send
// 128 new values back to any loop.
func stackValues(k int) shape {
	b := cat(bytes.Repeat(i64c(9), 128), []byte{0x02, 3}, bytes.Repeat([]byte{0x03, 3}, k))
	b = cat(b, localGet(0), []byte{0x42, 0x7f, 0x52, 0x0d}, leb(uint64(k)))
	b = cat(b, bytes.Repeat([]byte{0x1a}, 128), bytes.Repeat(i64c(7), 128), localGet(0), []byte{0xa7, 0x0e}, leb(uint64(k-1)))
	for i := range k {
		b = append(b, leb(uint64(i))...)
	}
	b = append(b, bytes.Repeat([]byte{0x0b}, k+1)...)
	return shape{0, b}
}

// shape is the frame of f: its locals and what it runs after its call.
type shape struct {
	locals int
	body   []byte
}

// shapes are functions with large frames: nests of loops of many locals, ifs
// and a br_table that merge many locals, many values on the stack across a
// call, and many values carried into nested loops. Each compiles in a few
// seconds at most: larger nests are refused (TestALongCompileIsRefused).
func shapes() []struct {
	name string
	shape
} {
	return []struct {
		name string
		shape
	}{
		{"50 loops of 50 locals", loopNest(50, 50)},
		{"100 loops of 100 locals", loopNest(100, 100)},
		{"50 loops of 300 locals", loopNest(50, 300)},
		{"300 loops of 50 locals", loopNest(300, 50)},
		{"200 ifs of 200 locals", merges(200, 200)},
		{"a br_table to 300 blocks of 100 locals", branches(300, 100)},
		{"1000 locals and 200 values across a call", stacked(1000, 200)},
		{"128 values into 100 loops", stackValues(100)},
	}
}

// Functions whose frames hold many values call themselves until they may not:
// serv's limit comes first, and never the limit of wazero's compiler, on
// every processor. In wazero's compiler a local that changes in a loop or an
// arm of an if is a new value where the paths meet, so the frame grows with
// the locals times the blocks.
func TestWazeroNeverStopsFirst(t *testing.T) {
	for _, tc := range shapes() {
		t.Run(tc.name, func(t *testing.T) {
			code := recursive(tc.locals, tc.body)
			r := newTestRuntime(t)
			_, err := r.Run(sha256.Sum256(code), code, state.Request{}, memStore{})
			if err == nil || err.Error() != "the app calls deeper than it may" {
				t.Errorf("ended with %.200v", err)
			}
		})
	}
}

// readsIn is k nested loops, each of which calls g and turns again while n
// is -1; the innermost reads each of the locals and changes none.
func readsIn(k, locals int) shape {
	b := bytes.Repeat([]byte{0x03, 0x40, 0x10, 2}, k)
	b = append(b, sumAll(locals)...)
	for range k {
		b = cat(b, localGet(0), []byte{0x42, 0x7f, 0x51, 0x0d, 0, 0x0b})
	}
	return shape{locals, b}
}

// turnsBack is one loop that reads each of the locals, and turns again by a
// br_table of the given labels, all to the loop, or leaves by its default.
func turnsBack(labels, locals int) shape {
	b := cat([]byte{0x02, 0x40, 0x03, 0x40}, sumAll(locals))
	b = cat(b, localGet(0), []byte{0xa7, 0x0e}, leb(uint64(labels)), bytes.Repeat([]byte{0}, labels), []byte{1, 0x0b, 0x0b})
	return shape{locals, b}
}

// copies is recursive with n functions of the shape: f and n-1 more after g.
func copies(n int, s shape) []byte {
	f := code(vec(cat(leb(uint64(s.locals)), []byte{i64})), cat([]byte{0x20, 0, 0x42, 1, 0x7c, 0x10, 1}, s.body, []byte{0x0b})...)
	funcs := [][]byte{leb(0), leb(1), leb(0)}
	codes := [][]byte{code(noLocals(), 0x42, 0, 0x10, 1, 0x0b), f, code(noLocals(), 0x0b)}
	for range n - 1 {
		funcs, codes = append(funcs, leb(1)), append(codes, f)
	}
	return wasm(
		sec(secType, functype("", ""), functype(tI64, ""), functype("", ""), stackType),
		sec(secFunction, funcs...),
		memory1,
		sec(secExport, export("serv_call", 0, 0)),
		sec(secCode, codes...),
	)
}

// cond is local.get 0; i64.eqz: a condition of f that is not known before.
var cond = []byte{0x20, 0, 0x50}

// runOf is f of recursive with unit n times, one after another.
func runOf(unit []byte, n int) []byte { return recursive(0, bytes.Repeat(unit, n)) }

// The units of runOf: an if, a br_if to the end of f, a block left by a
// br_if, and a read of local 0.
var (
	anIf   = cat(cond, []byte{0x04, 0x40, 0x0b})
	aBrIf  = cat(cond, []byte{0x0d, 0})
	aBlock = cat([]byte{0x02, 0x40}, cond, []byte{0x0d, 0, 0x0b})
	aRead  = []byte{0x20, 0, 0x1a}
)

// quietRuns is f of recursive with runs runs, one after another, each a block
// (or a loop) that no branch names, holding k empty blocks one after another:
// one way leads into the block after each of them.
func quietRuns(runs, k int, loop bool) []byte {
	open := byte(0x02)
	if loop {
		open = 0x03
	}
	unit := cat([]byte{open, 0x40}, bytes.Repeat([]byte{0x02, 0x40, 0x0b}, k), []byte{0x0b})
	return runOf(unit, runs)
}

// globalsNest is recursive, with globals mutable globals in the module and in
// f loops loops in each other, the innermost of which reads every global.
func globalsNest(globals, loops int) []byte {
	b := bytes.Repeat([]byte{0x03, 0x40, 0x10, 2}, loops)
	for i := range globals {
		b = cat(b, []byte{0x23}, leb(uint64(i)), []byte{0x1a})
	}
	for range loops {
		b = cat(b, localGet(0), []byte{0x42, 0x7f, 0x51, 0x0d, 0, 0x0b})
	}
	var gs [][]byte
	for range globals {
		gs = append(gs, []byte{i64, 1, 0x42, 0, 0x0b})
	}
	return wasm(
		sec(secType, functype("", ""), functype(tI64, ""), functype("", "")),
		sec(secFunction, leb(0), leb(1), leb(0)),
		memory1,
		sec(secGlobal, gs...),
		sec(secExport, export("serv_call", 0, 0)),
		sec(secCode,
			code(noLocals(), 0x42, 0, 0x10, 1, 0x0b),
			code(noLocals(), cat([]byte{0x20, 0, 0x42, 1, 0x7c, 0x10, 1}, b, []byte{0x0b})...),
			code(noLocals(), 0x0b)),
	)
}

// noCompiles is a runtime whose compiler fails the test: code it is given
// must be refused before it compiles.
func noCompiles(t *testing.T) *Runtime {
	r := newTestRuntime(t)
	hookCompile(r, func(wazero.Runtime, []byte) (wazero.CompiledModule, error) {
		t.Error("the code went to the compiler")
		return nil, errors.New("not compiled here")
	})
	return r
}

// Code whose compile would take wazero's compiler seconds or minutes is
// refused before it compiles, at the call and by the check, with the reason.
// The count that refuses it is of the code alone: no clock decides, and every
// node refuses the same code. The cases that were timed took 1.4 seconds to
// over 10 minutes to compile on an M2 under load (200 loops of 2000 locals did
// not end in 10 minutes); the shapes that run in TestWazeroNeverStopsFirst
// take 3 seconds at most, and 128 values into 167 loops, which the limit lets
// in, 1.2.
func TestALongCompileIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		code []byte
	}{
		{"200 loops of 200 locals", recursive(200, loopNest(200, 200).body)},
		{"300 loops of 300 locals", recursive(300, loopNest(300, 300).body)},
		{"200 loops of 2000 locals", recursive(2000, loopNest(200, 2000).body)},
		{"200 loops that read 200 locals", recursive(200, readsIn(200, 200).body)},
		{"a loop that reads 20000 locals", recursive(20000, readsIn(1, 20000).body)},
		{"a loop of 1000 locals that a br_table of 1000 labels turns", recursive(1000, turnsBack(1000, 1000).body)},
		{"8 functions of 100 loops of 100 locals", copies(8, loopNest(100, 100))},
		{"128 values into 168 loops, just over the limit", recursive(0, stackValues(168).body)},
		{"128 values into 300 loops", recursive(0, stackValues(300).body)},
		{"128 values into 1000 loops", recursive(0, stackValues(1000).body)},
		{"20000 ifs one after another", runOf(anIf, 20000)},
		{"20000 br_ifs one after another", runOf(aBrIf, 20000)},
		{"20000 blocks one after another", runOf(aBlock, 20000)},
		{"4000 br_ifs, then 20000 reads of a local", recursive(0, cat(bytes.Repeat(aBrIf, 4000), bytes.Repeat(aRead, 20000)))},
		{"20 loops that read 1500 globals", globalsNest(1500, 20)},
		{"300 blocks no branch names, each of 200 blocks", quietRuns(300, 200, false)},
		{"750 blocks no branch names, each of 50 blocks", quietRuns(750, 50, false)},
		{"400 blocks no branch names, each of 50 blocks", quietRuns(400, 50, false)},
		{"750 loops no branch names, each of 50 blocks", quietRuns(750, 50, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := run(noCompiles(t), tc.code)
			if err == nil || !strings.Contains(err.Error(), "would take too long to compile") {
				t.Fatalf("the call: %.300v", err) // the check would compile it for minutes
			}
			if checked := Check(tc.code); checked == nil || checked.Error() != err.Error() {
				t.Errorf("the check: %.300v", checked)
			}
		})
	}
}

// The work the rewrite counts is a function of the bytes alone, in integers:
// these numbers are the same on every computer (CI runs on two kinds of
// processors), and change only with the count, which then needs a new
// version of serv, as a change of the rewrite does.
func TestTheCompileWorkIsTheSameOnEveryComputer(t *testing.T) {
	for _, tc := range []struct {
		name string
		code []byte
		work uint64
	}{
		{"1000 ifs one after another", runOf(anIf, 1000), 100_522_087},
		{"1000 blocks one after another", runOf(aBlock, 1000), 110_483_087},
		{"100 loops of 100 locals", recursive(100, loopNest(100, 100).body), 252_977_987},
		{"20 loops that read 300 globals", globalsNest(300, 20), 84_917_367},
		{"128 values into 100 loops", recursive(0, stackValues(100).body), 388_520_126},
	} {
		if m, err := meter(tc.code); err != nil || m.work != tc.work {
			t.Errorf("%s: %d units, %v; want %d", tc.name, m.work, err, tc.work)
		}
	}
}

// Code above the limit that is on the log already (a node of another check
// wrote it, or anybody who writes to the log contract by hand) fails every
// call with the reason, before it compiles, and writes nothing: every node
// comes to the same state.
func TestALongCompileOnTheLogFailsTheCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		code []byte
	}{
		{"300 loops of 300 locals", recursive(300, loopNest(300, 300).body)},
		{"20000 ifs one after another", runOf(anIf, 20000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, app := &logchain.Mem{}, logchain.AppID{9}
			writer := node.New(c, app, logchain.Address{1}, nil)
			writer.SetCheck(func([]byte) error { return nil })
			if _, err := writer.Deploy(ctx, tc.code); err != nil {
				t.Fatal(err)
			}
			n := node.New(c, app, logchain.Address{2}, noCompiles(t))
			_, err := n.Write(ctx, state.EncodeCall([]byte("GET /\n"), nil))
			if !errors.Is(err, state.ErrAppFailed) || !strings.Contains(err.Error(), "would take too long to compile") {
				t.Errorf("the call: %v", err)
			}
			again := node.New(c, app, logchain.Address{3}, noCompiles(t))
			if err := again.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			if a, b := n.Status(), again.Status(); a.Root != b.Root || a.Applied != b.Applied {
				t.Errorf("the node that called: %+v; a node that replays the log: %+v", a, b)
			}
		})
	}
}

// The frame weight of a function bounds the frame wazero's compiler gives it.
// The test finds the deepest call that serv lets run, and the deepest wazero
// runs when serv's depth is not counted. When every weight bounds its frame,
// wazero goes at least 50,000,000 / maxStack times as deep, the bytes to
// which it grows a stack against the weight serv lets run. CI runs it on both
// kinds of processors.
func TestTheFrameWeightBoundsTheFrame(t *testing.T) {
	rt := testRuntime(t)
	thin := struct {
		name string
		shape
	}{"128 values into 167 loops", stackValues(167)} // where the weight comes closest, and the most loops the compile limit lets in
	for _, tc := range append(shapes(), thin) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			compiled, err := rt.CompileModule(ctx, mustMeter(t, bounded(tc.locals, tc.body)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = compiled.Close(ctx) }()
			// runs tells whether f(n) ends well, with the depth counted or not.
			runs := func(n uint64, counted bool) bool {
				mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = mod.Close(ctx) }()
				mod.ExportedGlobal(counterName).(api.MutableGlobal).Set(1 << 62)
				if !counted {
					mod.ExportedGlobal(depthName).(api.MutableGlobal).Set(1 << 63) // far below zero
				}
				_, err = mod.ExportedFunction("f").Call(ctx, n)
				return err == nil
			}
			deepest := func(counted bool) uint64 {
				lo, hi := uint64(0), uint64(1)
				for runs(hi, counted) {
					lo, hi = hi, 2*hi
				}
				for lo+1 < hi {
					if mid := (lo + hi) / 2; runs(mid, counted) {
						lo = mid
					} else {
						hi = mid
					}
				}
				return lo
			}
			serv, wazero := deepest(true), deepest(false)
			t.Logf("serv lets %d run, wazero %d: %.2f times", serv, wazero, float64(wazero)/float64(max(serv, 1)))
			if (wazero+1)*maxStack < (serv+1)*50_000_000 {
				t.Errorf("wazero stops at %d, serv at %d: a frame is above its weight", wazero, serv)
			}
		})
	}
}

// The serv imports an app may use.
var (
	request   = imported{"serv", "request", tI32 + tI32, tI64}
	headers   = imported{"serv", "headers", tI32 + tI32, tI64}
	respond   = imported{"serv", "respond", tI32 + tI32, ""}
	now       = imported{"serv", "now", "", tI64}
	sender    = imported{"serv", "sender", tI32, ""}
	kvGet     = imported{"serv", "kv_get", tI32 + tI32 + tI32 + tI32, tI64}
	kvSet     = imported{"serv", "kv_set", tI32 + tI32 + tI32 + tI32, ""}
	kvDel     = imported{"serv", "kv_del", tI32 + tI32, ""}
	sql       = imported{"serv", "sql", tI32 + tI32 + tI32 + tI32 + tI32, tI64}
	sqlResult = imported{"serv", "sql_result", tI32 + tI32, tI64}
)

// callOnce is a body that calls function 0 with the arguments, each one
// instruction, and drops what it gives. units is what the body costs: a unit
// for each argument, 16 for the call, 1 for the drop, 2 for the charge.
func callOnce(f imported, args ...[]byte) (body []byte, units int64) {
	body = append(cat(args...), 0x10, 0)
	units = int64(len(args)) + 16 + 2
	if f.results != "" {
		body, units = append(body, 0x1a), units+1
	}
	return body, units
}

// startUnits is what an instance of app costs before it runs: a call of 50
// steps, its page of memory, and its data.
func startUnits(data []byte) int64 { return (50 + 2048 + int64(len(data))/16) * 64 }

// Each host call costs what the same work costs a Linux program: 50 steps for
// the call, a step for every 16 bytes it copies, 300 for a look at a stored
// value, 4 times that and a step for every 4 bytes for a write.
func TestAHostCallIsCharged(t *testing.T) {
	data := []byte("k\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00" + strings.Repeat("v", 40) + "SELECT 1 + 1, 2 + 2, 3 + 3, 4 + 4, 5 + 5")
	value := bytes.Repeat([]byte("w"), 100)
	payload, heads := bytes.Repeat([]byte("p"), 40), []byte("host: example.org\naccept: text/x\n")
	for _, tc := range []struct {
		name  string
		f     imported
		args  [][]byte
		store memStore
		steps int64
	}{
		{"request", request, [][]byte{i32c(1024), i32c(64)}, nil, 50 + 40/16},
		{"request into a small buffer", request, [][]byte{i32c(1024), i32c(16)}, nil, 50 + 16/16},
		{"headers", headers, [][]byte{i32c(1024), i32c(64)}, nil, 50 + 33/16},
		{"respond", respond, [][]byte{i32c(0), i32c(100)}, nil, 50 + 100/16},
		{"now", now, nil, nil, 50},
		{"sender", sender, [][]byte{i32c(1024)}, nil, 50},
		{"kv_get", kvGet, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(64)}, memStore{"k": value}, 50 + 300 + (1+64)/16},
		{"kv_get of no value", kvGet, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(64)}, memStore{}, 50 + 300 + 1/16},
		{"kv_set", kvSet, [][]byte{i32c(0), i32c(1), i32c(16), i32c(40)}, memStore{}, 50 + 4*300 + 41/4},
		{"kv_del", kvDel, [][]byte{i32c(0), i32c(1)}, memStore{"k": value}, 50 + 4*300 + 1/4},
		{"sql_result with nothing", sqlResult, [][]byte{i32c(1024), i32c(64)}, nil, 50},
		{"sql of an app without SQL", sql, [][]byte{i32c(0), i32c(56), i32c(40), i32c(0), i32c(0)}, memStore{}, 50 + 40/16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRuntime(t)
			body, units := callOnce(tc.f, tc.args...)
			code := app([]imported{tc.f}, data, body...)
			store := tc.store
			if store == nil {
				store = memStore{}
			}
			_, used, err := runUsed(t, r, code, state.Request{Payload: payload, Headers: heads}, store)
			if err != nil {
				t.Fatal(err)
			}
			if want := startUnits(data) + units + tc.steps*64; used != want {
				t.Errorf("used %d units, want %d: %d for the call of the host", used, want, (used-startUnits(data)-units)/64)
			}
		})
	}
}

// A statement of SQL costs an app what it costs a Linux program, from the
// size of the database, the work SQLite counted and the size of the answer,
// besides the call and its bytes. The same statement on a database of its own
// tells what they are.
func TestSQLOfAnAppIsCharged(t *testing.T) {
	statements := []struct {
		write bool
		sql   string
	}{
		{true, "CREATE TABLE t (x); WITH RECURSIVE c (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 3000) INSERT INTO t SELECT i FROM c"},
		{false, "SELECT 1 + 1"},
	}
	for _, s := range statements {
		t.Run(s.sql[:12], func(t *testing.T) {
			alone := state.Scratch(sqldb.Engine{}, 0)
			var answer []byte
			var err error
			if s.write {
				answer, err = alone.SQLExec(s.sql, nil)
			} else {
				answer, err = alone.SQLQuery(s.sql, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			price := state.SQLPrice(uint64(alone.SQLSize()), alone.SQLWork(), uint64(len(answer)))

			write := int64(0)
			if s.write {
				write = 1
			}
			data := []byte(s.sql)
			body, units := callOnce(sql, i32c(write), i32c(0), i32c(int64(len(data))), i32c(0), i32c(0))
			r := newTestRuntime(t)
			_, used, err := runUsed(t, r, app([]imported{sql}, data, body...), state.Request{}, state.Scratch(sqldb.Engine{}, 0))
			if err != nil {
				t.Fatal(err)
			}
			if want := startUnits(data) + units + (50+int64(len(data))/16+int64(price))*64; used != want {
				t.Errorf("used %d units, want %d", used, want)
			}
		})
	}
}

// A Go app goes as deep as ordinary Go programs do: it decodes JSON nested
// 300 levels deep, ten times what documents and APIs nest, and a plain
// function calls itself 10,000 deep, as a walk of a deep tree does.
func TestAGoAppGoesDeep(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an app")
	}
	code := buildGo(t, "./testdata/deep")
	r := newTestRuntime(t)
	for _, request := range []string{"json 300", "down 10000"} {
		out, err := r.Run(sha256.Sum256(code), code, state.Request{Payload: []byte(request)}, memStore{})
		if _, n, _ := strings.Cut(request, " "); err != nil || string(out) != n {
			t.Errorf("%s: answered %q, %v", request, out, err)
		}
	}
}

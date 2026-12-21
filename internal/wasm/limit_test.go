package wasm

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"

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
// and a question and on every processor. A frame weighs 4096 bytes and 16 for
// each value it may hold: 8 instructions each, the variables (the locals,
// the globals, and 8 of the rewrite and memory) twice for every block, loop or
// if and twice more, and the parameters and results of its calls. serv_call:
// 8*2 + 8*3 + 1 = 41 values, 4752 bytes; f: 9*4 + 8*8 + 1 = 101 values, 5712
// bytes. 4752 + 5,873 frames of f fit in 32 MiB, one more does not.
func TestDepthIsACount(t *testing.T) {
	r := newTestRuntime(t)
	for _, query := range []bool{false, true} {
		req := state.Request{Query: query}
		if _, err := r.Run([32]byte{1}, deepTo(5_872), req, memStore{}); err != nil {
			t.Errorf("as deep as it may (a question: %v): %v", query, err)
		}
		_, err := r.Run([32]byte{2}, deepTo(5_873), req, memStore{})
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

// recursive is a module whose serv_call calls f(0). f(n) has the given i64
// locals after n, calls f(n+1) first, and then would run body, which may call
// g, a function that does nothing. So f calls itself for ever, with the
// frame that body makes it need.
func recursive(locals int, body []byte) []byte {
	return wasm(
		sec(secType, functype("", ""), functype(tI64, "")),
		sec(secFunction, leb(0), leb(1), leb(0)),
		memory1,
		sec(secExport, export("serv_call", 0, 0)),
		sec(secCode,
			code(noLocals(), 0x42, 0, 0x10, 1, 0x0b),
			code(vec(cat(leb(uint64(locals)), []byte{i64})), cat([]byte{0x20, 0, 0x42, 1, 0x7c, 0x10, 1}, body, []byte{0x0b})...),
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
func loopNest(k, locals int) []byte {
	b := bytes.Repeat([]byte{0x03, 0x40, 0x10, 2}, k)
	b = append(b, bump(locals)...)
	for range k {
		b = cat(b, localGet(0), []byte{0x42, 0x7f, 0x51, 0x0d, 0, 0x0b})
	}
	return recursive(locals, b)
}

// merges is k ifs one after the other, each of which sets every local in
// both arms, and then a call and a read of every local.
func merges(k, locals int) []byte {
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
	return recursive(locals, append(b, sumAll(locals)...))
}

// branches is k nested blocks that a br_table leaves to any of them, each
// followed by a change of every local, and then a call and a read of every
// local.
func branches(k, locals int) []byte {
	b := bytes.Repeat([]byte{0x02, 0x40}, k)
	b = cat(b, localGet(0), []byte{0xa7, 0x0e}, leb(uint64(k-1)))
	for i := range k {
		b = append(b, leb(uint64(i))...)
	}
	for range k {
		b = cat(b, []byte{0x0b}, bump(locals))
	}
	return recursive(locals, append(b, sumAll(locals)...))
}

// stacked has many locals, and many values on its stack across the call.
func stacked(locals, values int) []byte {
	var b []byte
	for i := 1; i <= locals; i++ {
		b = cat(b, localGet(0), i64c(int64(i)), []byte{0x7c}, localSet(i))
	}
	for i := 1; i <= values; i++ {
		b = append(b, localGet(i)...)
	}
	b = append(b, 0x10, 2)
	b = append(b, bytes.Repeat([]byte{0x7c}, values-1)...)
	return recursive(locals, append(append(b, 0x1a), sumAll(locals)...))
}

// Functions whose frames hold many values call themselves until they may not:
// serv's limit comes first, and never the limit of wazero's compiler, on
// every processor. In wazero's compiler a local that changes in a loop or an
// arm of an if is a new value where the paths meet, so the frame grows with
// the locals times the blocks.
func TestWazeroNeverStopsFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		code []byte
	}{
		{"50 loops of 50 locals", loopNest(50, 50)},
		{"100 loops of 100 locals", loopNest(100, 100)},
		{"200 loops of 200 locals", loopNest(200, 200)},
		{"300 loops of 300 locals", loopNest(300, 300)},
		{"50 loops of 300 locals", loopNest(50, 300)},
		{"300 loops of 50 locals", loopNest(300, 50)},
		{"200 ifs of 200 locals", merges(200, 200)},
		{"a br_table to 300 blocks of 100 locals", branches(300, 100)},
		{"1000 locals and 200 values across a call", stacked(1000, 200)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRuntime(t)
			_, err := r.Run(sha256.Sum256(tc.code), tc.code, state.Request{}, memStore{})
			if err == nil || err.Error() != "the app calls deeper than it may" {
				t.Errorf("ended with %.200v", err)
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

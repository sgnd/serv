package wasm

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sgnd/serv/internal/cgi"
	logchain "github.com/sgnd/serv/internal/chain" // chain is a helper of price_test.go
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
)

// says is an app without a step that answers every request with text.
func says(text string) []byte {
	return app([]imported{respond}, []byte(text), cat(i32c(0), i32c(int64(len(text))), []byte{0x10, 0})...)
}

// stepped is app with a second function of no parameters and results, which
// runs step and is exported as serv_migrate.
func stepped(imports []imported, data []byte, step, body []byte) []byte {
	types := [][]byte{functype("", "")}
	var imps [][]byte
	for i, f := range imports {
		types = append(types, functype(f.params, f.results))
		imps = append(imps, cat(str(f.module), str(f.name), []byte{0}, leb(uint64(i+1))))
	}
	n := uint64(len(imports))
	return wasm(
		sec(secType, types...),
		sec(secImport, imps...),
		sec(secFunction, leb(0), leb(0)),
		memory1,
		sec(secExport, export("memory", 2, 0), export("serv_call", 0, n), export("serv_migrate", 0, n+1)),
		sec(secCode, code(noLocals(), cat(body, []byte{0x0b})...), code(noLocals(), cat(step, []byte{0x0b})...)),
		sec(secData, cat(leb(0), []byte{0x41, 0, 0x0b}, str(string(data)))),
	)
}

// draws asks n times for the most random bytes there can be. Each takes
// 268,435,455 steps and some, and then fails, since no memory holds them.
func draws(n int) []byte {
	return bytes.Repeat(cat(i32c(0), i32c(-1), []byte{0x10, 1, 0x1a}), n)
}

// A step written with the SDK runs once at each deploy, with every service,
// and not at a request, a replay or a rollback. When it gives an error or
// breaks, the code before goes on with its data, whether the code was tried or
// is on the log already. A node that reads the log later has the same state.
func TestAnAppWithAStep(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an app")
	}
	older, newer := says("older"), buildGo(t, "./testdata/step")
	ctx, ledger := t.Context(), &logchain.Mem{Now: func() uint64 { return 1_700_000_000 }}
	at := func(sender byte) *node.Node {
		n := node.New(ledger, logchain.AppID{6}, logchain.Address{sender}, cgi.Either{Program: &cgi.Runner{}, Other: newTestRuntime(t)})
		n.SetCheck(Check)
		return n
	}
	n := at(1)
	write := func(entry []byte) {
		t.Helper()
		if _, err := n.Write(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	answers := func(want string) {
		t.Helper()
		var out []byte
		var err error
		n.View(func(m *state.Machine) { out, err = m.Query([]byte("GET /\n"), nil, 1_700_000_000) })
		if err != nil || string(out) != want {
			t.Errorf("the app answers %q, %v; want %q", out, err, want)
		}
	}
	deploy := func(code []byte) {
		t.Helper()
		if _, err := n.Deploy(ctx, code); err != nil {
			t.Fatal(err)
		}
	}
	deploy(older)
	for _, tc := range []struct{ fail, reason string }{
		{"the data is too old", `the step says "the data is too old"`},
		{"panic", "the app exited with code 2"},
	} {
		write(state.EncodeKVSet("fail", []byte(tc.fail)))
		before := n.Status()
		if _, err := n.Deploy(ctx, newer); err == nil || !strings.Contains(err.Error(), tc.reason) || n.Status() != before {
			t.Errorf("%s, tried: %v; something was written: %v", tc.fail, err, n.Status() != before)
		}
		entries := state.EncodeApp(newer) // by a node that did not try it
		for _, e := range entries[:len(entries)-1] {
			write(e)
		}
		if _, err := n.Write(ctx, entries[len(entries)-1]); !errors.Is(err, state.ErrMigration) || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("%s, on the log: %v", tc.fail, err)
		}
		if hash, _ := n.AppHash(); hash != sha256.Sum256(older) || n.Status().Root != before.Root {
			t.Errorf("%s: the app is %x, and the state is another: %v", tc.fail, hash, n.Status().Root != before.Root)
		}
		answers("older")
	}

	write(state.EncodeKVDel("fail"))
	deploy(newer)
	const rest = "0 bytes from 0000000000000000000000000000000000000000 at 1700000000; for an hour; second; a blob; "
	once := "x; " + rest + `{"columns":["x"],"rows":[[0]]} <nil>`
	answers(once)
	write(state.EncodeCall([]byte("POST /\n"), nil)) // takes the job, and runs no step
	answers(strings.Replace(once, "; second;", "; ;", 1))

	deploy(newer) // the same code again is a deploy again
	twice := "xx; " + rest + `{"columns":["x"],"rows":[[0],[1]]} <nil>`
	answers(twice)
	for _, back := range []struct {
		to     []byte
		answer string
	}{{older, "older"}, {newer, twice}} {
		if err := n.Rollback(ctx, sha256.Sum256(back.to), ""); err != nil {
			t.Fatal(err)
		}
		answers(back.answer)
	}

	late := at(2)
	if err := late.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if late.Status() != n.Status() {
		t.Errorf("a node that replays the log: %+v, the first %+v", late.Status(), n.Status())
	}
}

// A step may take 5,000 million steps, and a request of the same app still
// only 500 million. A step that takes more, or traps, leaves the code and the
// data before, though it wrote a value first. The state after one that works
// is the code and that value, written out.
func TestTheLimitOfAStep(t *testing.T) {
	imports := []imported{kvSet, wasiRandom}
	set := cat(i32c(0), i32c(1), i32c(1), i32c(5), []byte{0x10, 0}) // kv_set("a", "value")
	code := func(step []byte) []byte { return stepped(imports, []byte("avalue"), cat(set, step), draws(2)) }
	older := says("older")
	for _, tc := range []struct {
		name   string
		step   []byte
		reason string // empty: it works
	}{
		{"4,832 million steps", draws(18), ""},
		{"5,100 million steps", draws(19), "the app did not finish in 5000000000 steps"},
		{"a trap", []byte{0x00}, "running the app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, newer := &state.Machine{Runner: newTestRuntime(t)}, code(tc.step)
			var err error
			for _, c := range [][]byte{older, newer} {
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range state.EncodeApp(c) {
					_, err = m.Apply(logchain.Entry{Time: deployTime, Data: e})
				}
			}
			if tc.reason != "" {
				if !errors.Is(err, state.ErrMigration) || !strings.Contains(err.Error(), tc.reason) {
					t.Errorf("ended with %v, want %q", err, tc.reason)
				}
				if want := rootOf(withApp(older, map[string]string{})); m.Root() != want {
					t.Errorf("the state is %x, want that of the code before, %x", m.Root(), want)
				}
				if out, err := callAt(m, 200); err != nil || string(out) != "older" {
					t.Errorf("the app answers %q, %v", out, err)
				}
				return
			}
			if want := rootOf(withApp(newer, map[string]string{"k\x00a": "value"})); err != nil || m.Root() != want {
				t.Errorf("%v; the state is %x, want %x", err, m.Root(), want)
			}
			if _, err := callAt(m, 200); err == nil || !strings.Contains(err.Error(), "the app did not finish in 500000000 steps") {
				t.Errorf("a request of 537 million steps: %v", err)
			}
		})
	}
}

// The clock of a step begins at its start, as that of a request does, and a
// poll of more than the memory holds is refused also where a step could pay
// for it: the bytes of 2^28 subscriptions, and of their events, are 0 in 32 bits.
func TestWASIInAStep(t *testing.T) {
	keep := cat(i32c(0), i32c(1), i32c(1024), i32c(8), []byte{0x10, 0}) // kv_set("k", the 8 bytes at 1024)
	for _, tc := range []struct {
		name string
		f    imported
		body []byte
		ok   func(uint64) bool
	}{
		{"the clock", wasiClock, cat(i32c(1), i64c(0), i32c(1024), []byte{0x10, 1, 0x1a}),
			func(v uint64) bool { return v > 2000 && v < 10_000 }}, // a page of memory and some calls
		{"a large poll", wasiPoll, cat(i32c(1024), i32c(0), i32c(0), i32c(1<<28), i32c(2048), []byte{0x10, 1, 0x36, 2, 0}),
			func(v uint64) bool { return v == errnoFault }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, store := stepped([]imported{kvSet, tc.f}, []byte("k"), cat(tc.body, keep), nil), state.Scratch(nil, 7)
			if err := newTestRuntime(t).Migrate(sha256.Sum256(code), code, 7, store); err != nil {
				t.Fatal(err)
			}
			if v, _ := store.Get("k"); len(v) != 8 || !tc.ok(binary.LittleEndian.Uint64(v)) {
				t.Errorf("the step found %x", v)
			}
		})
	}
}

// Only a function without parameters and results is a step. Anything else of
// that name is refused before a deploy, and on the log it is a step that
// failed.
func TestAStepOfAnotherType(t *testing.T) {
	module := func(params, results string, kind byte, body ...byte) []byte {
		return wasm(
			sec(secType, functype("", ""), functype(params, results)),
			sec(secFunction, leb(0), leb(1)),
			memory1,
			sec(secExport, export("serv_call", 0, 0), export("serv_migrate", kind, uint64(1-kind/2))), // function 1, or memory 0
			sec(secCode, code(noLocals(), 0x0b), code(noLocals(), append(body, 0x0b)...)),
		)
	}
	for _, tc := range []struct {
		name string
		code []byte
		ok   bool
	}{
		{"a function", module("", "", 0), true},
		{"with a parameter", module(tI32, "", 0), false},
		{"with a result", module("", tI32, 0, 0x41, 0), false},
		{"a memory", module("", "", 2), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !HasStep(tc.code) {
				t.Error("it is code without a step")
			}
			ran := newTestRuntime(t).Migrate(sha256.Sum256(tc.code), tc.code, 0, memStore{})
			for _, err := range []error{Check(tc.code), ran} {
				if tc.ok && err != nil || !tc.ok && (err == nil || !strings.Contains(err.Error(), `"serv_migrate"`)) {
					t.Errorf("gave %v", err)
				}
			}
		})
	}
}

// Code without a step is not compiled at a deploy, and code that is cut short
// or is no module has none.
func TestCodeWithoutAStep(t *testing.T) {
	r := newTestRuntime(t)
	var compiles atomic.Int32
	hook(r, func([]byte) { compiles.Add(1) })
	with := stepped([]imported{kvSet}, []byte("k"), nil, nil)
	exports := bytes.Index(with, []byte("serv_migrate")) + len("serv_migrate") + 2 // the kind and the index after it
	for _, code := range [][]byte{nil, []byte("plain text"), nothing, says("serv_migrate"), with[:exports-1], with[:len(header)]} {
		if err := r.Migrate(sha256.Sum256(code), code, 0, memStore{}); err != nil || HasStep(code) {
			t.Errorf("%.40q: a step %v, %v", code, HasStep(code), err)
		}
	}
	if n := compiles.Load(); n != 0 {
		t.Errorf("%d compiles", n)
	}
	if !HasStep(with) {
		t.Error("a step is not seen")
	}
}

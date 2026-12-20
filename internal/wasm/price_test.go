package wasm

import (
	"bytes"
	"context"
	"math"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// BenchmarkPrice tells what a step of each kind of WebAssembly takes once the
// code is rewritten, in ns/step, and how many times as long as a step of plain
// arithmetic. No kind may take more than twice as long: the limit of steps of
// a request is also its limit of time. Run it on a quiet machine before a
// release, and change a weight in meter.go when a kind breaks the rule.
//
//	go test -run xxx -bench Price ./internal/wasm
func BenchmarkPrice(b *testing.B) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV2&^api.CoreFeatureSIMD))
	defer func() { _ = rt.Close(ctx) }() // nothing to do about a failed close in a benchmark
	var plain float64                    // ns for a unit of the first kind
	for _, k := range prices() {
		b.Run(strings.ReplaceAll(k.name, " ", "_"), func(b *testing.B) {
			compiled, err := rt.CompileModule(ctx, mustMeter(b, k.code))
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = compiled.Close(ctx) }()
			start := func() (api.Module, api.MutableGlobal) {
				mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions())
				if err != nil {
					b.Fatal(err)
				}
				g := mod.ExportedGlobal(counterName).(api.MutableGlobal)
				g.Set(math.MaxInt64)
				return mod, g
			}
			mod, counter := start()
			var used uint64
			for b.Loop() {
				if k.fresh {
					_ = mod.Close(ctx)
					mod, counter = start()
				}
				if _, err := mod.ExportedFunction("run").Call(ctx, k.turns); err != nil {
					b.Fatal(err)
				}
				used += math.MaxInt64 - counter.Get()
				counter.Set(math.MaxInt64)
			}
			_ = mod.Close(ctx)
			perUnit := float64(b.Elapsed().Nanoseconds()) / float64(used)
			b.ReportMetric(perUnit*unitsPerStep, "ns/step")
			if plain == 0 {
				plain = perUnit
				return
			}
			times := perUnit / plain
			b.ReportMetric(times, "×plain")
			if times > 2 {
				b.Errorf("a unit takes %.1f times as long as one of plain arithmetic", times)
			}
		})
	}
}

// price is a kind of work: a function run(n) that does it n times.
type price struct {
	name  string
	code  []byte
	turns uint64
	fresh bool // a new instance for every call: the work cannot be done twice in one
}

// The locals of run, after its parameter n.
const (
	lX    = 1 // i64, a value worked on
	lY    = 2 // f64, a value worked on
	lA    = 3 // i32, a value worked on
	lD    = 4 // i64, 3
	lK    = 5 // i32, 3
	lE    = 6 // f64, 3
	lZero = 7 // i32, 0
)

var runLocals = vec(cat(leb(1), []byte{i64}), cat(leb(1), []byte{f64}), cat(leb(1), []byte{i32}),
	cat(leb(1), []byte{i64}), cat(leb(1), []byte{i32}), cat(leb(1), []byte{f64}), cat(leb(1), []byte{i32}))

// prologue gives the locals their first values.
var prologue = cat(
	[]byte{0x42, 3, 0x21, lD, 0x41, 3, 0x21, lK},
	f64const(3), []byte{0x21, lE},
	f64const(3), []byte{0x21, lY},
	[]byte{0x42, 3, 0x21, lX, 0x41, 3, 0x21, lA},
)

func f64const(v float64) []byte {
	b := []byte{0x44}
	bits := math.Float64bits(v)
	for i := range 8 {
		b = append(b, byte(bits>>(8*i)))
	}
	return b
}

func f32const(v float32) []byte {
	b := []byte{0x43}
	bits := math.Float32bits(v)
	for i := range 4 {
		b = append(b, byte(bits>>(8*i)))
	}
	return b
}

// chain is start, then 16 times unit, then end: each unit works on what the
// one before it gave, so that they run one after the other.
func chain(start, unit, end []byte) []byte {
	return cat(start, bytes.Repeat(unit, 16), end)
}

// world for prices: run is function 0, nop function 1, and function 2 does
// nothing with as many locals as a function may have; table 0 holds nop
// at 0 and has 8192 entries; element segment 1 is passive with 4096 nops;
// memory has 2 pages; data segment 0 is passive with 64 KiB; global 0 is an
// i64 of the app's own.
func priced(body []byte) []byte {
	nops := make([][]byte, 4096)
	for i := range nops {
		nops[i] = leb(1)
	}
	return wasm(
		sec(secType, functype(tI32, ""), functype("", "")),
		sec(secFunction, leb(0), leb(1), leb(1)),
		sec(secTable, []byte{funcref, 0, 0x80, 0x40}),
		sec(secMemory, []byte{0, 2}),
		sec(secGlobal, []byte{i64, 1, 0x42, 0, 0x0b}),
		sec(secExport, export("run", 0, 0)),
		sec(secElement, cat(leb(0), []byte{0x41, 0, 0x0b}, vec(leb(1))), cat(leb(1), []byte{0}, vec(nops...))),
		raw(secDataCount, leb(1)),
		sec(secCode, loop(body), code(noLocals(), 0x0b), code(vec(cat(leb(maxLocals-1), []byte{i64})), 0x0b)),
		sec(secData, cat(leb(1), leb(65536), make([]byte, 65536))),
	)
}

// growing is a module for the work that grows: memory of 1 page that may grow
// to 2048, and a table of no entries that may grow to the limit.
func growing(body []byte) []byte {
	return wasm(
		sec(secType, functype(tI32, "")),
		sec(secFunction, leb(0)),
		sec(secTable, []byte{funcref, 0, 0}),
		sec(secMemory, []byte{1, 1, 0x80, 0x10}),
		sec(secExport, export("run", 0, 0)),
		sec(secCode, loop(body)),
	)
}

// loop is run(n): the prologue, then body n times.
func loop(body []byte) []byte {
	return code(runLocals, cat(prologue,
		[]byte{0x03, 0x40}, body,
		[]byte{0x20, 0, 0x41, 1, 0x6b, 0x22, 0, 0x0d, 0, 0x0b, 0x0b})...)
}

func prices() []price {
	get := func(l byte) []byte { return []byte{0x20, l} }
	set := func(l byte) []byte { return []byte{0x21, l} }
	ints := func(op byte, c uint64) []byte { // x = x op 3 + c, so that x stays large
		return chain(get(lX), cat(get(lD), []byte{op, 0x42}, sleb64(c), []byte{0x7c}), set(lX))
	}
	ints32 := func(op byte) []byte {
		return chain(get(lA), cat(get(lK), []byte{op, 0x41, 0x80, 0x80, 0x80, 0x80, 0x04, 0x6a}), set(lA))
	}
	floats := func(unit ...byte) []byte { // y = f(y) + 1
		return chain(get(lY), cat(unit, f64const(1), []byte{0xa0}), set(lY))
	}
	fill := []byte{0x41, 0, 0x41, 7, 0x41, 0x80, 0x80, 0x04, 0xfc, 11, 0}
	const touch = 16 // stores into every 4 KiB of a new page
	var grow []byte
	grow = append(grow, 0x41, 1, 0x40, 0, 0x41, 16, 0x74, 0x21, lA) // a = memory.grow(1) << 16
	for i := range touch {
		grow = append(grow, get(lA)...)
		grow = append(grow, 0x41)
		grow = append(grow, sleb64(uint64(i*4096))...)
		grow = append(grow, 0x6a, 0x41, 1, 0x3a, 0, 0) // i32.store8
	}
	return []price{
		{"plain: i64.add", priced(chain(get(lX), cat(get(lD), []byte{0x7c}), set(lX))), 10000, false},
		{"an empty loop", priced(nil), 100000, false},
		{"i64.mul", priced(chain(get(lX), cat(get(lD), []byte{0x7e}), set(lX))), 10000, false},
		{"i32.mul", priced(chain(get(lA), cat(get(lK), []byte{0x6c}), set(lA))), 10000, false},
		{"i64.popcnt", priced(chain(get(lX), cat([]byte{0x7b}, get(lD), []byte{0x7c}), set(lX))), 10000, false},
		{"i64.ctz", priced(chain(get(lX), cat([]byte{0x7a}, get(lD), []byte{0x7c}), set(lX))), 10000, false},
		{"i64.rotl", priced(chain(get(lX), cat(get(lD), []byte{0x89}), set(lX))), 10000, false},
		{"i64.shr_u", priced(chain(get(lX), cat(get(lD), []byte{0x88}), set(lX))), 10000, false},
		{"i64.lt_s", priced(chain(get(lA), cat(get(lX), get(lD), []byte{0x53, 0x6a}), set(lA))), 10000, false},
		{"f64.add", priced(chain(get(lY), cat(get(lE), []byte{0xa0}), set(lY))), 10000, false},
		{"f64.mul", priced(chain(get(lY), cat(get(lE), []byte{0xa2}), set(lY))), 10000, false},
		{"f64.min", priced(chain(get(lY), cat(get(lE), []byte{0xa4}), set(lY))), 10000, false},
		{"f64.copysign", priced(chain(get(lY), cat(get(lE), []byte{0xa6}), set(lY))), 10000, false},
		{"f64.neg", priced(chain(get(lY), []byte{0x9a}, set(lY))), 10000, false},
		{"f64.lt", priced(chain(get(lA), cat(get(lY), get(lE), []byte{0x63, 0x6a}), set(lA))), 10000, false},
		{"f64 to i64 bits and back", priced(chain(get(lY), []byte{0xbd, 0xbf}, set(lY))), 10000, false},
		{"f64.convert_i64_s", priced(chain(get(lY), []byte{0xbd, 0xb9}, set(lY))), 10000, false},
		{"f32.demote_f64 and back", priced(chain(get(lY), []byte{0xb6, 0xbb}, set(lY))), 10000, false},
		{"i32.div_u", priced(ints32(0x6e)), 10000, false},
		{"i32.rem_s", priced(ints32(0x6f)), 10000, false},
		{"i64.div_s", priced(ints(0x7f, 1<<62)), 10000, false},
		{"i64.div_u", priced(ints(0x80, 1<<62)), 10000, false},
		{"i64.rem_u", priced(ints(0x82, 1<<62)), 10000, false},
		{"f64.div", priced(floats(cat(get(lE), []byte{0xa3})...)), 10000, false},
		{"f64.sqrt", priced(floats(0x9f)), 10000, false},
		{"f32.div", priced(chain(cat(get(lY), []byte{0xb6}), cat(f32const(3), []byte{0x95}, f32const(1), []byte{0x92}), []byte{0xbb, 0x21, lY})), 10000, false},
		{"f32.sqrt", priced(chain(cat(get(lY), []byte{0xb6}), cat([]byte{0x91}, f32const(1), []byte{0x92}), []byte{0xbb, 0x21, lY})), 10000, false},
		{"f64.nearest", priced(floats(0x9e)), 10000, false},
		{"i64.trunc_f64_s", priced(chain(get(lY), cat([]byte{0xb0, 0xb9}, f64const(0.5), []byte{0xa0}), set(lY))), 10000, false},
		{"i64.trunc_sat_f64_s", priced(chain(get(lY), cat([]byte{0xfc, 6, 0xb9}, f64const(0.5), []byte{0xa0}), set(lY))), 10000, false},
		{"select", priced(chain(get(lX), cat(get(lD), get(lK), []byte{0x1b}), set(lX))), 10000, false},
		{"a store and a load", priced(chain(nil, cat([]byte{0x41, 8}, get(lX), []byte{0x37, 3, 0, 0x41, 8, 0x29, 3, 0}, set(lX)), nil)), 10000, false},
		{"global.get and global.set", priced(chain(nil, []byte{0x23, 0, 0x20, lD, 0x7c, 0x24, 0}, nil)), 10000, false},
		{"memory.size", priced(chain(nil, []byte{0x3f, 0, 0x1a}, nil)), 10000, false},
		{"a block and its end", priced(chain(nil, []byte{0x02, 0x40, 0x0b}, nil)), 10000, false},
		{"br_if not taken", priced(chain(nil, cat(get(lZero), []byte{0x0d, 0}), nil)), 10000, false},
		{"br_table of 64 labels", priced(chain(nil, cat([]byte{0x02, 0x40}, get(lK), []byte{0x0e, 64}, make([]byte, 65), []byte{0x0b}), nil)), 10000, false},
		{"a call", priced(chain(nil, []byte{0x10, 1}, nil)), 10000, false},
		{"call_indirect", priced(chain(nil, []byte{0x41, 0, 0x11, 1, 0}, nil)), 10000, false},
		{"a call of a function of many locals", priced([]byte{0x10, 2}), 1000, false},
		{"memory.fill of 64 KiB", priced(fill), 100, false},
		{"memory.copy of 32 KiB", priced([]byte{0x41, 0, 0x41, 0x80, 0x80, 0x02, 0x41, 0x80, 0x80, 0x02, 0xfc, 10, 0, 0}), 100, false},
		{"memory.init of 64 KiB", priced([]byte{0x41, 0, 0x41, 0, 0x41, 0x80, 0x80, 0x04, 0xfc, 8, 0, 0}), 100, false},
		{"table.fill of 4096", priced([]byte{0x41, 0, 0xd0, funcref, 0x41, 0x80, 0x20, 0xfc, 17, 0}), 100, false},
		{"table.copy of 4096", priced([]byte{0x41, 0x80, 0x20, 0x41, 0, 0x41, 0x80, 0x20, 0xfc, 14, 0, 0}), 100, false},
		{"table.init of 4096", priced([]byte{0x41, 0, 0x41, 0, 0x41, 0x80, 0x20, 0xfc, 12, 1, 0}), 100, false},
		{"table.grow by 1024", growing([]byte{0xd0, funcref, 0x41, 0x80, 0x08, 0xfc, 15, 0, 0x1a}), 64, true},
		{"memory.grow by a page, touched", growing(grow), 1000, true},
	}
}

func sleb64(v uint64) []byte { return appendS64(nil, int64(v)) }

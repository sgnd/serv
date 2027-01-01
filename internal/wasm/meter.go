package wasm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/sgnd/serv/internal/rv"
)

// meter rewrites a module so that it counts its own work. The rewrite is a
// function of the bytes of the module alone, so its count is the same on every
// computer, for the compiler and the interpreter of any version of wazero.
//
// Work is counted in units: a plain instruction is one, and unitsPerStep units
// are one step. The units left are in a new global, which the module exports
// as counterName. Each function keeps them in a new local: it loads the global
// when it starts and after every call, and stores it before every call, on its
// way out and before it stops. Host functions charge the global.
//
// A function has one way out: its body goes into a block of its results, and
// return becomes a branch to the end of that block. Every branch to the
// function's own label lands there too, since the block takes its place.
//
// The code of a function is cut into regions: from the start of the function,
// of a loop, of an arm of an if, or from after an end or a br_if, to the next
// such point. Every branch lands at the start of a region, so a region that
// begins runs to its end, unless it traps. Each region begins with a charge of
// the weights of all its instructions, and when the count goes below zero the
// function stores it and runs unreachable: a counter below zero after a trap
// tells that the units ran out. An instruction whose work grows with its
// operand (memory.grow, memory.fill, table.grow and the like) is charged once
// more right before it runs, for that operand.
//
// What it cannot count it refuses, with the reason: opcodes and sections it
// does not know, SIMD, threads, exceptions, tail calls, more than one memory, a
// start function, imports other than functions, and modules above its limits,
// among them code that would take wazero's compiler too long (compileLimit).
// Every index in the code has to name something of the module as it was
// written, so that an app cannot name the counter, which is one past them.
//
// How deep an app calls is a count too: every function has a frame weight, an
// upper bound of the stack one call of it takes, from the function alone
// (frameValues). It
// adds it to a second global, exported as depthName, when it starts, stops
// when the sum is above maxStack, and takes it off on its way out. So every
// processor stops a call at the same depth, before wazero's own limit.
//
// Where the bits of a float can be seen, a store, a reinterpret and the sign of
// copysign, a NaN becomes the one NaN of the RISC-V machine: which NaN an
// operation makes depends on the processor.
func meter(code []byte) (metered, error) {
	if len(code) > maxCode {
		return metered{}, fmt.Errorf("app code of %d bytes is above the limit of %d", len(code), maxCode)
	}
	if !bytes.HasPrefix(code, header) {
		return metered{}, malformed("it does not start with the header of version 1")
	}
	w := &rewriter{out: make([]byte, 0, len(code)+len(code)/2), size: len(code), maxWork: compileLimit(len(code))}
	w.out = append(w.out, header...)
	if err := w.sections(&reader{b: code, pos: len(header)}); err != nil {
		return metered{}, err
	}
	start := rv.CallSteps + w.dataBytes/rv.BytesAStep + w.pages*pageSteps + w.entries*8/rv.BytesAStep
	return metered{code: w.out, types: w.types + len(w.added), start: start, work: w.work}, nil
}

// metered is a module rewritten by meter.
type metered struct {
	code  []byte // the module to compile
	types int    // the function types it declares: wazero keeps each for the life of its runtime
	// start is what an instance costs, in steps, before any of its code runs:
	// a call, the bytes of its data, the pages of memory and the entries of
	// its tables it starts with.
	start uint64
	work  uint64 // of wazero's compile of it, as compileLimit counts it
}

const (
	// unitsPerStep is a step of about 10 ns in units: a plain instruction of
	// compiled code takes about 0.12 ns.
	unitsPerStep = 64

	// Work that grows with an operand costs what the same work costs a Linux
	// program: a step for every rv.BytesAStep bytes of memory.copy, memory.fill
	// and memory.init, the same for the 8 bytes of every entry of table.grow,
	// table.fill, table.copy and table.init, and rv.PageSteps for every page of
	// rv.PageSize in a page of 64 KiB that memory.grow asks for.
	pageSteps     = 65536 / rv.PageSize * rv.PageSteps
	unitsPerByte  = unitsPerStep / rv.BytesAStep
	unitsPerEntry = 8 * unitsPerByte
	unitsPerPage  = pageSteps * unitsPerStep

	// counterName is the export of the global that holds the units left, and
	// depthName that of the sum of the frame weights of the calls that run. An
	// export whose name starts with reservedPrefix is serv's.
	counterName    = "serv:units"
	depthName      = "serv:depth"
	reservedPrefix = "serv:"

	// The frame weight of a function is an upper bound of the frame that
	// wazero's compiler (wazevo, v1.12.0) gives it. That frame is 32 bytes,
	// 16 for every register it saves, a slot for every value it spills, never
	// shared, and the space for the arguments and results of its largest call
	// (backend/isa/arm64/machine.go:603-616, backend/isa/amd64/machine.go:
	// 2371-2388). A slot is the size of the value, at most 8 bytes, and the
	// slots are 16 bytes aligned. A register it saves held one of its values,
	// and there are fewer than 64. So the weight is frameFixed bytes, 16 for
	// each value up to the first 64, and slotSize for each value (frameValues)
	// and for each argument and result of its largest call.
	frameFixed = 64
	slotSize   = 8

	// maxStack is the sum the frame weights of the calls that run may reach.
	// wazero's compiler grows the stack of a call while it is at most
	// 50,000,000 bytes long (call_engine.go:694-716), so a call never needs
	// more than that. 32 MiB leaves a half again for the frames of wazero's
	// own between the calls of an app (the entry of a call, the calls of the
	// host) and for what the count misses. TestTheFrameWeightBoundsTheFrame
	// measures the margin on each kind of processor.
	maxStack = 32 << 20

	// The NaN of the RISC-V machine (internal/rv/float.go).
	canonical32 = 0x7fc00000
	canonical64 = 0x7ff8000000000000
)

// The limits of a module serv runs. A module above one is refused.
const (
	maxCode      = 32 << 20 // bytes of WebAssembly; Go apps here are 3 to 5 MB
	maxRewritten = 64 << 20 // bytes once rewritten; the Go apps of examples grow 1.43 times
	maxLocals    = 50_000   // parameters and locals of one function
	maxTable     = 65_536   // entries of a table, at the start and when it grows
	// maxTypes and maxTypeValues bound the function types of a module and the
	// parameters and results of one, because wazero keeps every type it was
	// given, by its text, for the life of its runtime. The Go apps of examples
	// declare 16 and 17 types. The rewrite adds at most one type for each of
	// them. So one module may make a runtime keep at most twice maxTypes times
	// maxTypeValues values, about 2.2 MiB of text at most.
	maxTypes      = 1024
	maxTypeValues = 128
	// maxDepth bounds how deep the blocks of a function nest.
	maxDepth = 4096
	// A module may make wazero's compiler do compileWork units of work, and
	// compileWorkPerByte more for each byte of its code (compileLimit). The Go
	// apps of examples make 153 and 165 for each byte: about half the share.
	compileWork        = 1 << 30
	compileWorkPerByte = 256
	// walkWeight is a step up the tree of dominators in units: it takes 13 to
	// 19 times the CPU time of a join.
	walkWeight = 20
)

// compileLimit is the units of work that the compile of code of size bytes
// may take: a bound of the work of wazero's compiler (wazevo, v1.12.0) that
// grows faster than the code.
//
// Each pass of the compile of a function was read. Its work grows with the
// code, or with one of these four, which the rewrite counts from the code as
// upper bounds:
//
//   - Joins, a unit each. The compiler turns a variable into a value of each
//     block where paths meet, and takes away the values not needed in rounds
//     until a round takes none (passRedundantPhiEliminationOpt,
//     ssa/pass.go:114-222). Each round looks, for each value of a block and
//     each way into it, at all the values that way brings
//     (resolveArgumentAlias, builder.go:706), and a loop in a loop costs a
//     round more (join).
//   - Steps up the tree of dominators, walkWeight units each. The
//     dominators (calculateDominators, ssa/pass_cfg.go:16-154), the loops
//     (subPassLoopDetection and isDominatedBy, pass_cfg.go:155-169 and
//     builder.go:748) and the forest of loops (pass_cfg.go:171-188) walk up
//     from each block and each way in; a variable is looked for up the
//     blocks one way leads into (findValue, builder.go:489-516); and a value
//     is live along the blocks between its definition and its use (the
//     register allocator's livenessAnalysis). The immediate dominator of a
//     block is an ancestor of every block that leads into it, so its depth is
//     at most the least depth of those and one: after a br_if, a charge of
//     the rewrite and the end of a block, loop or if (after). Each block, way
//     in and instruction counts its depth.
//   - The ways into a block, squared, a unit each: the layout of blocks
//     looks, for each way in, through all the ways in
//     (ssa/pass_blk_layouts.go:81, :219, :226).
//   - The variables times the blocks, a unit each: a variable looked for
//     where ways meet, and the values live through a loop.
//
// The variables are the parameters, the locals and the globals, memory, and
// those of the rewrite (frontend/frontend.go:370-451); memory.fill and
// table.fill are loops of wazero's own (frontend/lower.go:665-760).
//
// On an Apple M2 a join took 1.6 to 1.8 ns of CPU, a step up 21 to 31 ns and
// a way in squared 0.53 ns. So compileWork takes about 2 seconds of CPU at
// most, and the share of a byte 0.46 microseconds: with the rest of a
// compile, 3 seconds and one more for each MB of code (T, in
// TestWhatTheLimitLetsInCompilesInTime). A reading can miss a pass: that
// test of random and hostile modules is the check of the bound.
func compileLimit(size int) uint64 { return compileWork + compileWorkPerByte*uint64(size) }

// The weights of instructions, in units. An instruction not named here is
// plain, apart from blocks, loops and ends, which are free. Every region that
// is charged costs weightCharge more, for the charge itself. BenchmarkPrice
// measures them: no kind may take more than twice as long for a unit as plain
// arithmetic does.
const (
	weightPlain        = 1
	weightCharge       = 2 // a subtraction, a comparison and a branch not taken
	weightCount        = 2 // clz and ctz
	weightMultiply     = 4
	weightBrTable      = 4
	weightFloat        = 8  // arithmetic and comparisons of f32 and f64
	weightConvert      = 16 // between integers and floats, between f32 and f64, and reinterpret
	weightCall         = 16
	weightTruncSat     = 16 // a float to an integer, saturating
	weightPopcnt       = 32
	weightDivide       = 32 // div and rem of i32 and i64
	weightCallIndirect = 32
	weightFloatDivide  = 64 // div and sqrt of f32 and f64
	weightTruncate     = 64 // a float to an integer, with a trap
	// A float that may be seen costs a comparison more, for its NaN.
	weightNaN = weightFloat
)

var header = []byte("\x00asm\x01\x00\x00\x00")

func malformed(format string, a ...any) error {
	return fmt.Errorf("app code is not a valid WebAssembly module: "+format, a...)
}

// refused is a module that may be valid WebAssembly, but whose steps serv does
// not count.
func refused(what string) error {
	return fmt.Errorf("serv does not count the steps of %s", what)
}

// Section ids.
const (
	secCustom    = 0
	secType      = 1
	secImport    = 2
	secFunction  = 3
	secTable     = 4
	secMemory    = 5
	secGlobal    = 6
	secExport    = 7
	secStart     = 8
	secElement   = 9
	secCode      = 10
	secData      = 11
	secDataCount = 12
	secTag       = 13
)

// sectionRank is the place each section must have; 0 is a section that is
// not known.
var sectionRank = [...]int{
	secType: 1, secImport: 2, secFunction: 3, secTable: 4, secMemory: 5, secGlobal: 6,
	secExport: 7, secStart: 8, secElement: 9, secDataCount: 10, secCode: 11, secData: 12,
}

// Value types.
const (
	i32       = 0x7f
	i64       = 0x7e
	f32       = 0x7d
	f64       = 0x7c
	v128      = 0x7b
	funcref   = 0x70
	externref = 0x6f
)

// rewriter is the state of one rewrite.
type rewriter struct {
	out []byte

	types        int
	params       []uint32 // of each type
	blockTypes   [][]byte // of each type: the block type of its results, for the block of a body
	added        [][]byte // types of results alone, after the types of the module, for blockTypes
	funcImports  uint32
	funcs        uint32   // imported and defined
	funcTypes    []byte   // the function section, to read the type of each code again
	typeOf       []uint32 // the type of each function, imported and defined
	results      []uint32 // of each type
	tables       uint32
	memories     uint32
	globals      uint32 // of the module as written: the counter is the next one
	elements     uint32
	data         uint32
	hasDataCount bool
	sawCode      bool

	// What an instance starts with: the bytes of data segments, the pages of
	// memory and the entries of tables.
	dataBytes, pages, entries uint64

	wroteGlobals, wroteExports bool

	// Reused from one function to the next.
	body, region, open, tail []byte
	opened                   []uint64
	meets                    []meet

	// For the work of the compile (compileLimit): the bytes of the code, the
	// units its compile may take, and those of the functions so far.
	size    int
	maxWork uint64
	work    uint64

	// For the frame weight (function.write): mutable is how many globals of
	// the module are mutable, clock counts the blocks opened in the module,
	// and written holds, for every variable, the clock when it was written
	// last, so that a block counts a variable once.
	mutable uint32
	clock   uint64
	written []uint64
}

func (w *rewriter) sections(r *reader) error {
	last := 0
	tail := -1 // where the custom sections at the end of the output begin
	for r.pos < len(r.b) {
		start := r.pos
		id := r.byte()
		size := r.u32()
		if r.err != nil {
			return r.err
		}
		if uint64(size) > uint64(len(r.b)-r.pos) {
			return malformed("section %d is longer than the code", id)
		}
		raw := r.b[start : r.pos+int(size)]
		p := &reader{b: r.b[r.pos : r.pos+int(size)]}
		r.pos += int(size)
		if id == secCustom {
			// What it holds means nothing to the code: wazero reads names and
			// debug information from it. It stays as it is.
			if tail < 0 {
				tail = len(w.out)
			}
			w.out = append(w.out, raw...)
			continue
		}
		tail = -1
		if id == secTag {
			return refused("exceptions")
		}
		if int(id) >= len(sectionRank) || sectionRank[id] == 0 {
			return malformed("section id %d is unknown", id)
		}
		if sectionRank[id] <= last {
			return malformed("section %d comes out of order or twice", id)
		}
		last = sectionRank[id]
		if last > sectionRank[secGlobal] {
			w.writeGlobals(nil, 0)
		}
		if last > sectionRank[secExport] {
			w.writeExports(nil, 0)
		}
		keep := true // the section stays as it is
		var err error
		switch id {
		case secType:
			err, keep = w.typeSection(p), false
		case secImport:
			err = w.importSection(p)
		case secFunction:
			err = w.functionSection(p)
		case secTable:
			err, keep = w.tableSection(p), false
		case secMemory:
			err = w.memorySection(p)
		case secGlobal:
			err, keep = w.globalSection(p), false
		case secExport:
			err, keep = w.exportSection(p), false
		case secStart:
			err = refused("a start function: it runs before serv can give it units")
		case secElement:
			err = w.elementSection(p)
		case secDataCount:
			w.data, w.hasDataCount = p.u32(), true
		case secCode:
			err, keep = w.codeSection(p), false
		case secData:
			err = w.dataSection(p)
		}
		if err == nil {
			err = p.err
		}
		if err == nil && p.pos != len(p.b) {
			err = malformed("section %d has bytes after its end", id)
		}
		if err != nil {
			return err
		}
		if keep {
			w.out = append(w.out, raw...)
		}
		if len(w.out) > maxRewritten {
			return tooLarge()
		}
	}
	// The counter's sections go before the custom sections at the end, so that
	// the module ends as it was written: wazero refuses a module that ends in a
	// custom section of no data, and has to refuse the rewrite of it too.
	var end []byte
	if tail >= 0 && !w.wroteExports {
		end = bytes.Clone(w.out[tail:])
		w.out = w.out[:tail]
	}
	w.writeGlobals(nil, 0)
	w.writeExports(nil, 0)
	w.out = append(w.out, end...)
	if w.funcs > w.funcImports && !w.sawCode {
		return malformed("it has %d functions and no code for them", w.funcs-w.funcImports)
	}
	return nil
}

func tooLarge() error {
	return fmt.Errorf("app code would be above %d bytes once it counts its steps", maxRewritten)
}

func (w *rewriter) typeSection(p *reader) error {
	n := p.u32()
	if n > maxTypes {
		return fmt.Errorf("app code declares %d function types, above the limit of %d", n, maxTypes)
	}
	w.types = int(n)
	w.params = make([]uint32, 0, n)
	w.blockTypes = make([][]byte, 0, n)
	entries := p.pos
	for i := uint32(0); i < n && p.err == nil; i++ {
		switch form := p.byte(); form {
		case 0x60:
		case 0x4e, 0x4f, 0x50, 0x5e, 0x5f:
			return refused("types of the GC proposal")
		default:
			return malformed("type %d has form 0x%02x", i, form)
		}
		params := p.u32()
		for j := uint32(0); j < params && p.err == nil; j++ {
			if err := p.valueType(); err != nil {
				return err
			}
		}
		results := p.u32()
		if uint64(params)+uint64(results) > maxTypeValues && p.err == nil {
			return fmt.Errorf("app code declares a type of %d parameters and results, above the limit of %d", uint64(params)+uint64(results), maxTypeValues)
		}
		at := p.pos
		for j := uint32(0); j < results && p.err == nil; j++ {
			if err := p.valueType(); err != nil {
				return err
			}
		}
		w.params = append(w.params, params)
		w.results = append(w.results, results)
		w.blockTypes = append(w.blockTypes, w.blockType(i, params, p.b[at:p.pos]))
	}
	if p.err != nil {
		return p.err
	}
	s := append(appendU32(nil, n+uint32(len(w.added))), p.b[entries:]...)
	for _, results := range w.added {
		s = append(appendU32(append(s, 0x60, 0), uint32(len(results))), results...)
	}
	w.out = appendSection(w.out, secType, s)
	return nil
}

// blockType is the block type for the body of a function of type i: no
// value, one value, or a type of the same results and no parameters. A type
// with parameters and more than one result gets such a type of its own, after
// the types of the module, so that no index of the module moves.
func (w *rewriter) blockType(i, params uint32, results []byte) []byte {
	switch {
	case len(results) == 0:
		return []byte{0x40}
	case len(results) == 1:
		return results
	case params == 0:
		return appendS64(nil, int64(i))
	}
	w.added = append(w.added, results)
	return appendS64(nil, int64(w.types+len(w.added)-1))
}

func (w *rewriter) importSection(p *reader) error {
	n := p.u32()
	for i := uint32(0); i < n && p.err == nil; i++ {
		p.name()
		p.name()
		switch kind := p.byte(); kind {
		case 0x00:
			t := p.u32()
			if p.err == nil && int(t) >= w.types {
				return malformed("import %d is of type %d of %d", i, t, w.types)
			}
			w.funcImports++
			w.typeOf = append(w.typeOf, t)
		case 0x01, 0x02, 0x03, 0x04:
			return refused("an import other than a function: serv gives an app functions only")
		default:
			if p.err == nil {
				return malformed("import %d is of kind 0x%02x", i, kind)
			}
		}
	}
	w.funcs = w.funcImports
	return nil
}

func (w *rewriter) functionSection(p *reader) error {
	n := p.u32()
	for i := uint32(0); i < n && p.err == nil; i++ {
		t := p.u32()
		if p.err == nil && int(t) >= w.types {
			return malformed("function %d is of type %d of %d", i, t, w.types)
		}
		w.typeOf = append(w.typeOf, t)
	}
	if uint64(w.funcs)+uint64(n) >= 1<<32 {
		return malformed("it has too many functions")
	}
	w.funcs += n
	w.funcTypes = p.b
	return nil
}

// tableSection gives every table a maximum of maxTable entries, so that
// table.grow beyond it answers -1, as the standard lets it.
func (w *rewriter) tableSection(p *reader) error {
	n := p.u32()
	s := appendU32(nil, n)
	for i := uint32(0); i < n && p.err == nil; i++ {
		ref := p.byte()
		if ref != funcref && ref != externref {
			if p.err == nil {
				return refused(fmt.Sprintf("tables of type 0x%02x", ref))
			}
			break
		}
		flags := p.byte()
		switch {
		case flags > 3:
			return refused("tables of 64-bit indexes")
		case flags > 1:
			return refused("shared tables")
		}
		lo, hi := p.u32(), uint32(maxTable)
		if flags == 1 {
			hi = min(p.u32(), maxTable)
		}
		if p.err == nil && lo > maxTable {
			return fmt.Errorf("app code starts a table with %d entries, above the limit of %d", lo, maxTable)
		}
		s = appendU32(appendU32(append(s, ref, 1), lo), hi)
		w.tables++
		w.entries += uint64(lo)
	}
	w.out = appendSection(w.out, secTable, s)
	return nil
}

func (w *rewriter) memorySection(p *reader) error {
	n := p.u32()
	if n > 1 {
		return refused("more than one memory")
	}
	for i := uint32(0); i < n && p.err == nil; i++ {
		flags := p.byte()
		switch {
		case flags > 3:
			return refused("a memory of 64-bit addresses")
		case flags > 1:
			return refused("shared memory")
		}
		w.pages = uint64(p.u32())
		if flags == 1 {
			p.u32()
		}
		w.memories++
	}
	return nil
}

func (w *rewriter) globalSection(p *reader) error {
	n := p.u32()
	entries := p.pos
	for i := uint32(0); i < n && p.err == nil; i++ {
		if err := p.valueType(); err != nil {
			return err
		}
		mut := p.byte()
		if mut > 1 && p.err == nil {
			return malformed("global %d has mutability %d", i, mut)
		}
		w.mutable += uint32(mut)
		// Its first value may read only the globals before it.
		if err := w.constant(p, i); err != nil {
			return err
		}
	}
	if p.err != nil {
		return p.err
	}
	w.globals = n
	w.writeGlobals(p.b[entries:], n)
	return nil
}

// writeGlobals writes the global section once: the globals of the module,
// then the counter and the depth. A module without globals gets them where its
// section would have been.
func (w *rewriter) writeGlobals(entries []byte, n uint32) {
	if w.wroteGlobals {
		return
	}
	w.wroteGlobals = true
	s := append(appendU32(nil, n+2), entries...)
	s = append(s, i64, 1, opI64Const, 0, opEnd) // mutable, starts at 0
	s = append(s, i64, 1, opI64Const, 0, opEnd)
	w.out = appendSection(w.out, secGlobal, s)
}

func (w *rewriter) exportSection(p *reader) error {
	n := p.u32()
	entries := p.pos
	for i := uint32(0); i < n && p.err == nil; i++ {
		name := p.name()
		kind := p.byte()
		x := p.u32()
		if p.err != nil {
			break
		}
		if bytes.HasPrefix(name, []byte(reservedPrefix)) {
			return refused(fmt.Sprintf("an app that exports %q: names that start with %q are serv's", name, reservedPrefix))
		}
		var limit uint32
		switch kind {
		case 0x00:
			limit = w.funcs
		case 0x01:
			limit = w.tables
		case 0x02:
			limit = w.memories
		case 0x03:
			limit = w.globals
		case 0x04:
			return refused("exceptions")
		default:
			return malformed("export %d is of kind 0x%02x", i, kind)
		}
		if x >= limit {
			return malformed("export %q names index %d of %d", name, x, limit)
		}
		if string(name) == stepName && (kind != 0x00 || w.params[w.typeOf[x]] > 0 || w.results[w.typeOf[x]] > 0) {
			return fmt.Errorf("app code exports %q, the name of the migration step, and it is not a function without parameters and results", stepName)
		}
	}
	if p.err != nil {
		return p.err
	}
	w.writeExports(p.b[entries:], n)
	return nil
}

// writeExports writes the export section once: the exports of the module, then
// the counter and the depth.
func (w *rewriter) writeExports(entries []byte, n uint32) {
	if w.wroteExports {
		return
	}
	w.wroteExports = true
	s := append(appendU32(nil, n+2), entries...)
	s = append(appendU32(s, uint32(len(counterName))), counterName...)
	s = appendU32(append(s, 0x03), w.globals)
	s = append(appendU32(s, uint32(len(depthName))), depthName...)
	s = appendU32(append(s, 0x03), w.globals+1)
	w.out = appendSection(w.out, secExport, s)
}

func (w *rewriter) elementSection(p *reader) error {
	n := p.u32()
	for i := uint32(0); i < n && p.err == nil; i++ {
		flags := p.u32()
		if flags > 7 {
			if p.err == nil {
				return malformed("element segment %d has flags %d", i, flags)
			}
			break
		}
		if flags == 2 || flags == 6 {
			if t := p.u32(); p.err == nil && t >= w.tables {
				return malformed("element segment %d names table %d of %d", i, t, w.tables)
			}
		}
		if flags&1 == 0 { // active: where it goes
			if err := w.constant(p, w.globals); err != nil {
				return err
			}
		}
		if flags&3 != 0 { // a kind of element or a type of reference
			kind := p.byte()
			if flags < 4 && kind != 0x00 && p.err == nil {
				return malformed("element segment %d is of kind 0x%02x", i, kind)
			}
			if flags >= 4 && kind != funcref && kind != externref && p.err == nil {
				return malformed("element segment %d holds type 0x%02x", i, kind)
			}
		}
		count := p.u32()
		for j := uint32(0); j < count && p.err == nil; j++ {
			if flags < 4 {
				if f := p.u32(); p.err == nil && f >= w.funcs {
					return malformed("element segment %d names function %d of %d", i, f, w.funcs)
				}
			} else if err := w.constant(p, w.globals); err != nil {
				return err
			}
		}
	}
	w.elements = n
	return nil
}

func (w *rewriter) dataSection(p *reader) error {
	n := p.u32()
	if w.hasDataCount && p.err == nil && n != w.data {
		return malformed("it has %d data segments and counts %d", n, w.data)
	}
	for i := uint32(0); i < n && p.err == nil; i++ {
		switch flags := p.u32(); flags {
		case 0:
			if err := w.constant(p, w.globals); err != nil {
				return err
			}
		case 1:
		case 2:
			if p.u32() != 0 && p.err == nil {
				return refused("more than one memory")
			}
			if err := w.constant(p, w.globals); err != nil {
				return err
			}
		default:
			if p.err == nil {
				return malformed("data segment %d has flags %d", i, flags)
			}
		}
		size := p.u32()
		p.skip(size)
		w.dataBytes += uint64(size)
	}
	return nil
}

// constant reads a constant expression: one instruction, then end. It may
// read a global below globals only, so never the counter.
func (w *rewriter) constant(p *reader, globals uint32) error {
	switch op := p.byte(); op {
	case 0x41:
		p.s32()
	case opI64Const:
		p.s64()
	case 0x43:
		p.skip(4)
	case 0x44:
		p.skip(8)
	case 0xd0:
		if t := p.byte(); t != funcref && t != externref && p.err == nil {
			return malformed("ref.null of type 0x%02x", t)
		}
	case 0xd2:
		if f := p.u32(); p.err == nil && f >= w.funcs {
			return malformed("ref.func of function %d of %d", f, w.funcs)
		}
	case opGlobalGet:
		if g := p.u32(); p.err == nil && g >= globals {
			return malformed("a constant reads global %d of %d", g, globals)
		}
	default:
		if p.err == nil {
			return refused(fmt.Sprintf("a constant expression with opcode 0x%02x", op))
		}
	}
	if end := p.byte(); end != opEnd && p.err == nil {
		return refused("a constant expression of more than one instruction")
	}
	return p.err
}

// codeSection writes the rewritten code straight into the output. The size of
// the section is written in five bytes once it is known, as LEB128 allows.
func (w *rewriter) codeSection(p *reader) error {
	n := p.u32()
	if p.err != nil {
		return p.err
	}
	if n != w.funcs-w.funcImports {
		return malformed("it has %d functions and code for %d", w.funcs-w.funcImports, n)
	}
	w.sawCode = true
	w.out = append(w.out, secCode, 0, 0, 0, 0, 0)
	sizeAt := len(w.out) - 5
	w.out = appendU32(w.out, n)
	types := &reader{b: w.funcTypes}
	types.u32()
	for i := uint32(0); i < n && p.err == nil; i++ {
		size := p.u32()
		if p.err != nil || uint64(size) > uint64(len(p.b)-p.pos) {
			return malformed("the code of function %d is longer than its section", w.funcImports+i)
		}
		t := types.u32()
		if types.err != nil || int(t) >= len(w.params) {
			return malformed("function %d has no type", w.funcImports+i)
		}
		f := function{w: w, in: reader{b: p.b[p.pos : p.pos+int(size)]}, body: w.body[:0], region: w.region[:0], open: w.open[:0], meets: w.meets[:0]}
		p.pos += int(size)
		err := f.rewrite(w.params[t], w.results[t], w.blockTypes[t])
		w.body, w.region, w.open, w.opened, w.meets = f.body, f.region, f.open, f.opened, f.meets
		if err != nil {
			return fmt.Errorf("function %d: %w", w.funcImports+i, err)
		}
		w.out = append(appendU32(w.out, uint32(len(f.body))), f.body...)
		if len(w.out) > maxRewritten {
			return tooLarge()
		}
	}
	size := uint32(len(w.out) - sizeAt - 5)
	for i := range 5 {
		w.out[sizeAt+i] = byte(size>>(7*i))&0x7f | 0x80
	}
	w.out[sizeAt+4] &^= 0x80
	return nil
}

// function is the rewrite of the code of one function.
type function struct {
	w  *rewriter
	in reader

	body   []byte // what is written of the rewrite
	region []byte // the instructions of the region not charged yet
	weight uint64 // of the region
	open   []byte // the kind of every block that is open: block, loop, if or else

	locals       uint32   // parameters and locals of the function as written
	instructions uint64   // of the function as written
	values       uint64   // that its instructions and their rewrite make at most
	merged       uint64   // values where paths meet: see write
	maxCall      uint64   // parameters and results of its largest call
	opened       []uint64 // when each open block was opened, the block of the body first
	counter      uint32   // the local that holds the units left
	scratch      uint32   // an i32 local for an operand that is charged
	seen32       uint32   // an f32 and an f64 local for a float that may be seen
	seen64       uint32

	// For the work of the compile (compileLimit): a meet for every block that
	// is open, in the order of open; the ways into the block of the body; the
	// loops open now and the most that were; the joins of a round; the depth
	// in the tree of dominators of the block the code is in now (at most);
	// the steps up that tree, the ways in squared and the blocks.
	meets          []meet
	ways           uint64
	loops, deepest uint64
	joins          uint64
	depth, walks   uint64
	dead           bool // the code now does not run: after unreachable, br, br_table or return
	fan, blocks    uint64
}

// meet is the block where the paths of an open block, loop or if meet: the
// first block of a loop, the block after the others. values are those of its
// type, besides the variables.
type meet struct {
	values, ways uint64
	start        uint64 // the depth of the block where it began
	// least is the least depth of a block that leads into the block after it,
	// of those in code that runs (noWay while there is none), and dead tells
	// that it began in code that does not run.
	least uint64
	dead  bool
	// Of an if: a way into the block after comes from its first arm, and from
	// its else or the else it does not have.
	fromThen, fromElse bool
}

// noWay is the least depth of no way at all.
const noWay = ^uint64(0)

// block counts a block that wazero's compiler makes, at depth in the tree of
// dominators.
func (f *function) block(depth uint64) {
	f.blocks++
	f.walks += depth
}

// rewrite writes the function with its body in a block of the results of the
// function, block, of results values.
func (f *function) rewrite(params, results uint32, block []byte) error {
	if err := f.localDecls(params); err != nil {
		return err
	}
	at := len(f.body)
	f.opened = f.w.opened[:0]
	f.enter(uint64(results))
	for {
		if f.in.pos == len(f.in.b) {
			return malformed("a function has no end")
		}
		done, err := f.instruction()
		if err == nil {
			err = f.in.err
		}
		if err != nil {
			return err
		}
		if len(f.w.out)+len(f.body)+len(f.region) > maxRewritten {
			return tooLarge()
		}
		if done {
			if f.in.pos != len(f.in.b) {
				return malformed("a function has bytes after its end")
			}
			if err := f.work(uint64(results)); err != nil {
				return err
			}
			f.frame(at, block)
			return nil
		}
	}
}

// frame puts around the body at at, now that it is written and its frame
// weight known, what a call does first and last. First: load the counter, add
// the weight to the depth and stop above maxStack, and open the block of the
// body. After the end of that block, the one way out: store the counter and
// take the weight off the depth.
func (f *function) frame(at int, block []byte) {
	values := f.frameValues()
	weight := int64(frameFixed + 16*min(values, 64) + slotSize*(values+f.maxCall))
	f.body = f.store(f.body)
	f.body = append(f.addDepth(f.body, -weight), opEnd)
	f.w.tail = append(f.w.tail[:0], f.body[at:]...)
	b := f.addDepth(f.load(f.body[:at]), weight)
	b = appendU32(append(b, opGlobalGet), f.w.globals+1)
	b = appendS64(append(b, opI64Const), maxStack)
	b = append(b, opI64GtS, opIf, 0x40, opUnreachable, opEnd, opBlock)
	f.body = append(append(b, block...), f.w.tail...)
}

// frameValues counts the values wazero's compiler can make for a call of the
// function: an upper bound of the values it may spill. They are
//
//   - the parameters, the locals and the globals, and the base and the length
//     of memory, which its frontend keeps as variables
//     (frontend/frontend.go:370-451), with the 4 locals and 2 globals of the
//     rewrite;
//   - the values of each instruction and of the code the rewrite puts around
//     it (instructionValues), and the parameters and results of each call;
//   - the values made where paths meet (write).
func (f *function) frameValues() uint64 {
	return uint64(f.locals) + uint64(f.w.globals) + 8 + 16 + f.values + f.merged // 16 for the entry and the way out
}

// calls counts a call of type t: its results, and what wazero loads again
// after it (frontend/lower.go:4345-4359), are values; its parameters and
// results need room on the stack.
func (f *function) calls(t uint32) {
	f.values += uint64(f.w.results[t]) + f.reloadWeight()
	f.maxCall = max(f.maxCall, uint64(f.w.params[t])+uint64(f.w.results[t]))
}

// enter opens a block of arity parameters and results: wazero makes each a
// parameter of a block it makes for it (frontend/lower.go:1316-1335,
// 1376-1385), a value.
func (f *function) enter(arity uint64) {
	f.w.clock++
	f.opened = append(f.opened, f.w.clock)
	f.merged += arity
}

// The variables of write: all that a call may change (memory and the
// mutable globals), then the globals, then the locals.
func (f *function) reloaded() uint32       { return 0 }
func (f *function) global(g uint32) uint32 { return 1 + g }
func (f *function) local(l uint32) uint32  { return 1 + f.w.globals + 2 + l }
func (f *function) reloadWeight() uint64   { return 2 + uint64(f.w.mutable) + 2 }

// write counts the values a write of variable v makes where paths meet. A
// variable becomes a new value, a parameter of a block, only at a block with
// more than one way in or at the first block of a loop (ssa/builder.go:489-580),
// and wazero then removes every such parameter whose ways in all bring the
// same value (ssa/pass.go:114-175, until nothing changes). The ways into the
// block after a block, a loop or an if, and into the first block of a loop,
// all start where it opened. So a variable is a new value of a block only
// when it is written inside it, and at most once a block: wazero makes one
// block where paths meet for each block, loop and if, the first block of a
// loop and the one after an if or a block (frontend/lower.go:1305-1412).
// The blocks of the ifs of the rewrite have one way in: their then arm
// stops.
//
// A call, memory.grow and work that grows with an operand write memory and
// all mutable globals, the counter and the depth among them
// (frontend/lower.go:4345-4359): together one variable of reloadWeight
// values.
//
// The blocks that count v already are the ones opened before its last
// write and still open: a prefix of f.opened, which is in the order of the
// clock.
func (f *function) write(v uint32, weight uint64) {
	if need := int(v) + 1; need > len(f.w.written) {
		f.w.written = append(f.w.written, make([]uint64, need-len(f.w.written))...)
	}
	last := f.w.written[v]
	counted := sort.Search(len(f.opened), func(i int) bool { return f.opened[i] > last })
	f.merged += uint64(len(f.opened)-counted) * weight
	f.w.written[v] = f.w.clock
}

// join counts the joins of a block where paths meet, for one round
// (compileLimit): every variable and the values of the block's type, squared,
// for each way in. A block that one way leads into has no such values, but
// the first block of a loop has them before its way back is known.
func (f *function) join(m meet, loop bool) error {
	if !loop && m.ways < 2 {
		return nil
	}
	values := uint64(f.locals) + uint64(f.w.globals) + 8 + m.values
	left := f.w.maxWork - f.w.work - f.joins
	if values > left/values || m.ways > left/(values*values) {
		return f.w.slowCompile()
	}
	f.joins += values * values * m.ways
	return nil
}

// work counts the work of the compile of the function, when its end is read:
// the joins of the block of the body, which results values, in rounds, one
// for each loop in another and two more; the steps up the tree of
// dominators; the ways in squared; and the variables times the blocks. In
// code of at most maxCode bytes each term is below 2^60, so the sum does not
// wrap.
func (f *function) work(results uint64) error {
	if err := f.join(meet{values: results, ways: f.ways + 1}, false); err != nil {
		return err
	}
	f.fan += (f.ways + 1) * (f.ways + 1)
	variables := uint64(f.locals) + uint64(f.w.globals) + 8
	work := f.joins*(f.deepest+2) + walkWeight*f.walks + f.fan + variables*f.blocks
	if work > f.w.maxWork-f.w.work {
		return f.w.slowCompile()
	}
	f.w.work += work
	return nil
}

// branch counts a way to label l from a block at depth from: into the meet
// of the block it names. A branch to a loop leads into its first block, not
// the block after it.
func (f *function) branch(l uint32, from uint64) {
	f.walks += f.depth
	if i := len(f.meets) - 1 - int(l); i >= 0 {
		f.meets[i].ways++
		if !f.dead && f.open[i] != opLoop {
			f.meets[i].least = min(f.meets[i].least, from)
			f.meets[i].fromThen = f.meets[i].fromThen || f.open[i] == opIf
			f.meets[i].fromElse = f.meets[i].fromElse || f.open[i] == opElse
		}
	} else {
		f.ways++ // the block of the body
	}
}

func (w *rewriter) slowCompile() error {
	return fmt.Errorf("with it, the code would take too long to compile: more than %d units of work of wazero's compiler, the most for code of %d bytes", w.maxWork, w.size)
}

// addDepth adds weight to the depth.
func (f *function) addDepth(b []byte, weight int64) []byte {
	b = appendU32(append(b, opGlobalGet), f.w.globals+1)
	b = appendS64(append(b, opI64Const), weight)
	return appendU32(append(b, opI64Add, opGlobalSet), f.w.globals+1)
}

// localDecls copies the locals and adds the counter and the scratch locals.
func (f *function) localDecls(params uint32) error {
	n := f.in.u32()
	start := f.in.pos
	total := uint64(params)
	for i := uint32(0); i < n && f.in.err == nil; i++ {
		total += uint64(f.in.u32())
		if err := f.in.valueType(); err != nil {
			return err
		}
		if total > maxLocals {
			return fmt.Errorf("it has more than %d parameters and locals", maxLocals)
		}
	}
	if f.in.err != nil {
		return f.in.err
	}
	if total > maxLocals {
		return fmt.Errorf("it has more than %d parameters and locals", maxLocals)
	}
	f.locals = uint32(total)
	f.counter, f.scratch, f.seen32, f.seen64 = f.locals, f.locals+1, f.locals+2, f.locals+3
	f.body = append(appendU32(f.body, n+4), f.in.b[start:f.in.pos]...)
	f.body = append(f.body, 1, i64, 1, i32, 1, f32, 1, f64)
	return nil
}

// Opcodes the rewrite writes or acts on.
const (
	opUnreachable = 0x00
	opBlock       = 0x02
	opLoop        = 0x03
	opIf          = 0x04
	opElse        = 0x05
	opEnd         = 0x0b
	opBr          = 0x0c
	opBrIf        = 0x0d
	opBrTable     = 0x0e
	opReturn      = 0x0f
	opCall        = 0x10
	opLocalGet    = 0x20
	opLocalSet    = 0x21
	opLocalTee    = 0x22
	opGlobalGet   = 0x23
	opGlobalSet   = 0x24
	opI64Const    = 0x42
	opF32Const    = 0x43
	opF64Const    = 0x44
	opI64LtS      = 0x53
	opI64GtS      = 0x55
	opF32Ne       = 0x5c
	opF64Ne       = 0x62
	opI64Add      = 0x7c
	opI64Sub      = 0x7d
	opI64Mul      = 0x7e
	opI64ExtendU  = 0xad
	opSelect      = 0x1b
	opPrefixMisc  = 0xfc
)

// instruction reads one instruction and writes it with what the rewrite puts
// around it. It tells when it was the end of the function.
func (f *function) instruction() (done bool, err error) {
	in := &f.in
	start := in.pos
	op := in.byte()
	f.instructions++
	f.walks += f.depth // a variable it reads is looked for up the tree
	weight := uint64(weightPlain)
	var (
		closes bool   // a region starts after it
		calls  bool   // the counter is stored first and loaded after
		per    uint64 // units for each unit of the i32 operand on top
	)
	switch op {
	case opUnreachable, 0x01, 0x1a, 0x1b: // unreachable, nop, drop, select
	case opBlock, opLoop, opIf:
		arity, err := f.blockType()
		if err != nil {
			return false, err
		}
		if len(f.open) == maxDepth {
			return false, fmt.Errorf("its blocks nest deeper than %d", maxDepth)
		}
		f.open = append(f.open, op)
		f.enter(arity)
		m := meet{values: arity, ways: 1, start: f.depth, least: noWay, dead: f.dead} // a block and a loop: the way from before
		switch op {
		case opIf:
			m.ways = 2           // the end of its first arm, and the end of the else or no else
			f.block(f.depth + 1) // the blocks of its arms
			f.block(f.depth + 1)
			f.depth++
		case opLoop:
			f.loops++
			f.deepest = max(f.deepest, f.loops)
			f.depth++ // its first block
			f.block(f.depth)
		}
		f.meets = append(f.meets, m)
		if op != opIf {
			weight = 0
		}
		closes = op != opBlock
	case opElse:
		if len(f.open) == 0 || f.open[len(f.open)-1] != opIf {
			return false, malformed("else without if")
		}
		f.open[len(f.open)-1] = opElse
		m := &f.meets[len(f.meets)-1]
		if !f.dead { // the end of the first arm leads into the block after
			m.least, m.fromThen = min(m.least, f.depth), true
		}
		f.depth, f.dead = m.start+1, m.dead
		closes = true
	case opEnd: // the last one ends the block of the body
		weight, closes = 0, true
		if len(f.open) == 0 {
			done = true
		} else {
			// A loop: its first block, which the ways in reach; the block
			// after it has the way from its end alone.
			top := len(f.open) - 1
			if err := f.join(f.meets[top], f.open[top] == opLoop); err != nil {
				return false, err
			}
			if f.open[top] == opLoop {
				f.loops--
			}
			f.fan += f.meets[top].ways * f.meets[top].ways
			f.after(top)
			f.open, f.meets = f.open[:top], f.meets[:top]
			f.opened = f.opened[:len(f.opened)-1]
		}
	case opBr, opBrIf:
		err = f.label(f.depth)
		closes = op == opBrIf
		if op == opBrIf { // the code after it is in a block of its own
			f.depth++
			f.block(f.depth)
		}
	case opBrTable:
		weight = weightBrTable
		n := in.u32()
		if uint64(n) >= uint64(len(in.b)-in.pos) {
			return false, malformed("br_table with %d labels", n)
		}
		for i := uint32(0); i <= n && in.err == nil; i++ {
			if err := f.label(f.depth + 1); err != nil { // from a block of its own for each label
				return false, err
			}
			f.block(f.depth + 1)
		}
	case opReturn: // a branch to the end of the block of the body
		f.ways++
		f.walks += f.depth
	case opCall:
		weight, calls = weightCall, true
		x := in.u32()
		if err = f.index(x, f.w.funcs, "function"); err == nil && in.err == nil {
			f.calls(f.w.typeOf[x])
		}
	case 0x11: // call_indirect
		weight, calls = weightCallIndirect, true
		y := in.u32()
		if err = f.index(y, uint32(f.w.types), "type"); err == nil && in.err == nil {
			f.calls(y)
			err = f.index(in.u32(), f.w.tables, "table")
		}
	case 0x1c: // select with a type
		if n := in.byte(); n != 1 && in.err == nil {
			return false, malformed("select with %d types", n)
		}
		err = in.valueType()
	case opLocalGet, opLocalSet, opLocalTee:
		x := in.u32()
		if err = f.index(x, f.locals, "local"); err == nil && op != opLocalGet {
			f.write(f.local(x), 1)
		}
	case opGlobalGet, opGlobalSet:
		g := in.u32()
		if err = f.index(g, f.w.globals, "global"); err == nil && op == opGlobalSet {
			f.write(f.global(g), 1)
		}
	case 0x25, 0x26: // table.get, table.set
		err = f.index(in.u32(), f.w.tables, "table")
	case 0x3f: // memory.size
		err = f.memory()
	case 0x40: // memory.grow
		err, per = f.memory(), unitsPerPage
	case 0x41:
		in.s32()
	case opI64Const:
		in.s64()
	case 0x43:
		in.skip(4)
	case 0x44:
		in.skip(8)
	case 0xd0: // ref.null
		if t := in.byte(); t != funcref && t != externref && in.err == nil {
			return false, malformed("ref.null of type 0x%02x", t)
		}
	case 0xd1: // ref.is_null
	case 0xd2: // ref.func
		err = f.index(in.u32(), f.w.funcs, "function")
	case opPrefixMisc:
		weight, per, err = f.misc()
	case 0x06, 0x07, 0x08, 0x09, 0x0a, 0x18, 0x19, 0x1f:
		return false, refused("exceptions")
	case 0x12, 0x13, 0x15:
		return false, refused("tail calls")
	case 0x14, 0xd3, 0xd4, 0xd5, 0xd6:
		return false, refused("typed function references")
	case 0xfb:
		return false, refused("the GC proposal")
	case 0xfd:
		return false, refused("SIMD")
	case 0xfe:
		return false, refused("threads")
	default:
		switch {
		case 0x28 <= op && op <= 0x3e: // loads and stores
			err = f.memarg()
		case 0x45 <= op && op <= 0xc4: // numbers
			weight = numberWeight(op)
		default:
			return false, malformed("opcode 0x%02x is unknown", op)
		}
	}
	if err != nil || in.err != nil {
		return false, err
	}
	f.values += instructionValues(op)
	switch op {
	case 0x38, 0x98, 0xbc: // f32.store, the sign of f32.copysign, i32.reinterpret_f32
		weight += weightNaN
		f.region = f.canonical(f.region, f32)
		f.write(f.local(f.seen32), 1)
		f.values += 3 // a constant, a comparison and a select
	case 0x39, 0xa6, 0xbd: // the same for f64
		weight += weightNaN
		f.region = f.canonical(f.region, f64)
		f.write(f.local(f.seen64), 1)
		f.values += 3
	}
	if weight > 0 { // in a region that is charged, which writes the counter
		f.write(f.local(f.counter), 1)
	}
	switch {
	case per != 0:
		// wazero makes memory.fill and table.fill a loop of its own, which
		// two ways lead into, and a block after it that two ways lead into
		// (frontend/lower.go:665-700, :740-760). Each instruction charged
		// for its operand counts as one.
		f.deepest = max(f.deepest, f.loops+1)
		f.block(f.depth + 1) // before the loop, its block, and after it
		f.block(f.depth + 2)
		f.block(f.depth + 1)
		f.depth++
		f.charged()
		for _, loop := range []bool{true, false} {
			if err := f.join(meet{ways: 2}, loop); err != nil {
				return false, err
			}
		}
		f.region = f.chargeOperand(f.region, per)
		f.write(f.local(f.scratch), 1)
		f.write(f.reloaded(), f.reloadWeight())
		// The charge of the operand, 6, and what wazero loads again and
		// keeps across the calls of the loop it makes of the work, 8 and
		// reloadWeight.
		f.values += 6 + 8 + f.reloadWeight()
	case calls:
		f.region = f.store(f.region)
		f.write(f.reloaded(), f.reloadWeight())
		f.values++ // the counter, loaded after the call
	}
	switch op {
	case opUnreachable, opBr, opBrTable, opReturn: // the code after it does not run
		f.dead = true
	}
	if op == opReturn {
		f.region = appendU32(append(f.region, opBr), uint32(len(f.open)))
	} else {
		f.region = append(f.region, in.b[start:in.pos]...)
	}
	if calls {
		f.region = f.load(f.region)
	}
	f.weight += weight
	if closes {
		f.close()
	}
	return done, nil
}

// numberWeight is the weight of an instruction on numbers, 0x45 to 0xc4.
func numberWeight(op byte) uint64 {
	switch {
	case 0x6d <= op && op <= 0x70, 0x7f <= op && op <= 0x82: // div and rem
		return weightDivide
	case op == 0x91 || op == 0x95 || op == 0x9f || op == 0xa3: // sqrt and div of floats
		return weightFloatDivide
	case 0xa8 <= op && op <= 0xab, 0xae <= op && op <= 0xb1: // trunc of a float to an integer
		return weightTruncate
	case op == 0x69 || op == 0x7b:
		return weightPopcnt
	case op == 0x67 || op == 0x68 || op == 0x79 || op == 0x7a:
		return weightCount
	case op == 0x6c || op == 0x7e:
		return weightMultiply
	case 0xb2 <= op && op <= 0xbf:
		return weightConvert
	case 0x5b <= op && op <= 0x66, 0x8b <= op && op <= 0xa6:
		return weightFloat
	}
	return weightPlain
}

// misc reads an instruction of prefix 0xfc: its weight, and its price for each
// unit of its operand. Its code is one byte, as wazero's compiler reads it.
func (f *function) misc() (weight, per uint64, err error) {
	in := &f.in
	code := in.byte()
	switch code {
	case 0, 1, 2, 3, 4, 5, 6, 7: // saturating float to integer
		return weightTruncSat, 0, nil
	case 8: // memory.init
		if err := f.dataIndex(); err != nil {
			return 0, 0, err
		}
		return weightPlain, unitsPerByte, f.memory()
	case 9: // data.drop
		return weightPlain, 0, f.dataIndex()
	case 10: // memory.copy
		if err := f.memory(); err != nil {
			return 0, 0, err
		}
		return weightPlain, unitsPerByte, f.memory()
	case 11: // memory.fill
		return weightPlain, unitsPerByte, f.memory()
	case 12: // table.init
		if err := f.index(in.u32(), f.w.elements, "element segment"); err != nil {
			return 0, 0, err
		}
		return weightPlain, unitsPerEntry, f.index(in.u32(), f.w.tables, "table")
	case 13: // elem.drop
		return weightPlain, 0, f.index(in.u32(), f.w.elements, "element segment")
	case 14: // table.copy
		if err := f.index(in.u32(), f.w.tables, "table"); err != nil {
			return 0, 0, err
		}
		return weightPlain, unitsPerEntry, f.index(in.u32(), f.w.tables, "table")
	case 15, 17: // table.grow, table.fill
		return weightPlain, unitsPerEntry, f.index(in.u32(), f.w.tables, "table")
	case 16: // table.size
		return weightPlain, 0, f.index(in.u32(), f.w.tables, "table")
	}
	if in.err != nil {
		return 0, 0, in.err
	}
	return 0, 0, refused(fmt.Sprintf("instruction 0xfc 0x%02x", code))
}

// blockType reads the type of a block, and gives how many parameters and
// results it has.
func (f *function) blockType() (uint64, error) {
	in := &f.in
	switch b := in.peek(); {
	case b == 0x40:
		in.pos++
		return 0, nil
	case b == i32 || b == i64 || b == f32 || b == f64 || b == funcref || b == externref:
		in.pos++
		return 1, nil
	case b == v128:
		return 0, refused("SIMD")
	case b >= 0x40 && b < 0x80:
		return 0, refused(fmt.Sprintf("a block of type 0x%02x", b))
	}
	t := in.s33()
	if err := f.index(t, uint32(f.w.types), "type"); err != nil || in.err != nil {
		return 0, err
	}
	return uint64(f.w.params[t]) + uint64(f.w.results[t]), nil
}

// instructionValues is at most how many values an instruction leaves that
// wazero may give a slot: 1 for one with a result, none for one without. A
// value gets a slot only when it is loaded again after it lost its register
// (backend/regalloc/regalloc.go:244-263), at a call or when registers run
// out; then the value whose next use is the farthest loses it (:266-300).
// So the temporaries that one instruction makes and uses at once never get
// one. The results of calls and what a call loads again are counted by
// calls.
func instructionValues(op byte) uint64 {
	switch {
	case op <= opCall+1 || op == 0x1a, opLocalGet <= op && op <= opLocalTee,
		op == opGlobalSet, op == 0x26, 0x36 <= op && op <= 0x3e:
		return 0 // control, calls, drop, locals, global.set, table.set, stores
	}
	return 1
}

// after sets the depth at the end of the block, loop or if open[top] to that
// of the block after it, and counts that block. Its immediate dominator is
// an ancestor of every block that leads into it (ssa/pass_cfg.go:16-154), so
// its depth is at most the least depth of those and one. Into the block after
// a loop leads the end of its body alone; into the block after a block or an
// if, its end, its branches, and an if without else (frontend/lower.go:
// 1438-1477). Only ways from code that runs count: wazero takes the blocks of
// code that does not run away before it finds dominators, and then nothing
// may lead into the block after, and the code after it does not run either.
// When ways come from both arms of an if, the immediate dominator is the
// block where the if began: the blocks of its arms are its children, and
// each arm lies below the block of its arm.
func (f *function) after(top int) {
	m := &f.meets[top]
	switch f.open[top] {
	case opLoop:
		f.depth++ // below the end of its body, if that runs
		f.block(f.depth)
		return
	case opIf: // no else: its block leads into the block after
		if !f.dead {
			m.least, m.fromThen = min(m.least, f.depth), true
		}
		if !m.dead {
			m.least, m.fromElse = min(m.least, m.start+1), true
		}
	case opElse:
		if !f.dead {
			m.least, m.fromElse = min(m.least, f.depth), true
		}
	default:
		if !f.dead {
			m.least = min(m.least, f.depth)
		}
	}
	f.dead = m.least == noWay
	switch {
	case m.fromThen && m.fromElse, f.dead: // dead: its code is counted, but wazero walks none of it
		f.depth = m.start + 1
	default:
		f.depth = m.least + 1
	}
	f.block(f.depth)
}

// label reads the depth of a branch from a block at depth from. A branch to
// the function's own label lands at the end of the block of the body, which
// takes its place.
func (f *function) label(from uint64) error {
	l := f.in.u32()
	depth := uint32(len(f.open))
	if f.in.err == nil && l > depth {
		return malformed("a branch to depth %d in %d blocks", l, depth)
	}
	f.branch(l, from)
	return nil
}

func (f *function) memarg() error {
	align := f.in.u32()
	f.in.u32()
	if align >= 0x40 && f.in.err == nil {
		return refused("more than one memory")
	}
	return nil
}

// memory reads the memory of an instruction: one byte, 0, as wazero reads it.
func (f *function) memory() error {
	if b := f.in.byte(); b != 0 && f.in.err == nil {
		return refused("more than one memory")
	}
	return nil
}

func (f *function) dataIndex() error {
	if !f.w.hasDataCount {
		return malformed("memory.init or data.drop without a data count section")
	}
	return f.index(f.in.u32(), f.w.data, "data segment")
}

// index checks that x names one of the n things of its kind in the module as
// written. The counter is one past them: an index to it is refused here,
// although the rewrite would make it valid.
func (f *function) index(x, n uint32, kind string) error {
	if f.in.err == nil && x >= n {
		return malformed("%s %d of %d", kind, x, n)
	}
	return nil
}

// close ends a region: its charge, then its instructions. A region of no
// weight holds only blocks, loops and ends, and is not charged.
// charged counts the blocks of a charge of the rewrite: the if of
// stopBelowZero, its arms and the block after it.
func (f *function) charged() {
	f.block(f.depth + 1)
	f.block(f.depth + 1)
	f.block(f.depth + 1)
	f.depth++
}

func (f *function) close() {
	if f.weight > 0 {
		f.values += 4 // the values of the charge
		f.body = f.charge(f.body, f.weight+weightCharge)
		f.charged()
	}
	f.body = append(f.body, f.region...)
	f.region, f.weight = f.region[:0], 0
}

// load copies the counter from the global into the local.
func (f *function) load(b []byte) []byte {
	b = appendU32(append(b, opGlobalGet), f.w.globals)
	return appendU32(append(b, opLocalSet), f.counter)
}

// store copies the counter from the local into the global.
func (f *function) store(b []byte) []byte {
	b = appendU32(append(b, opLocalGet), f.counter)
	return appendU32(append(b, opGlobalSet), f.w.globals)
}

// charge takes weight units off the counter, and stops below zero.
func (f *function) charge(b []byte, weight uint64) []byte {
	b = appendU32(append(b, opLocalGet), f.counter)
	b = appendS64(append(b, opI64Const), int64(weight))
	return f.stopBelowZero(append(b, opI64Sub))
}

// chargeOperand takes per units for each unit of the i32 on top of the stack
// off the counter, and leaves that i32 where it was.
func (f *function) chargeOperand(b []byte, per uint64) []byte {
	b = appendU32(append(b, opLocalTee), f.scratch)
	b = appendU32(append(b, opLocalGet), f.counter)
	b = appendU32(append(b, opLocalGet), f.scratch)
	b = appendS64(append(b, opI64ExtendU, opI64Const), int64(per))
	return f.stopBelowZero(append(b, opI64Mul, opI64Sub))
}

// canonical puts the one NaN of type t in place of the float on top of the
// stack when it is a NaN: select(NaN, x, x != x).
func (f *function) canonical(b []byte, t byte) []byte {
	local, ne, nan := f.seen64, byte(opF64Ne), binary.LittleEndian.AppendUint64([]byte{opF64Const}, canonical64)
	if t == f32 {
		local, ne, nan = f.seen32, opF32Ne, binary.LittleEndian.AppendUint32([]byte{opF32Const}, canonical32)
	}
	b = append(appendU32(append(b, opLocalSet), local), nan...)
	for range 3 {
		b = appendU32(append(b, opLocalGet), local)
	}
	return append(b, ne, opSelect)
}

// stopBelowZero keeps the count on top of the stack in the local counter, and
// stops when it is below zero.
func (f *function) stopBelowZero(b []byte) []byte {
	b = appendU32(append(b, opLocalTee), f.counter)
	b = append(b, opI64Const, 0, opI64LtS, opIf, 0x40)
	return append(f.store(b), opUnreachable, opEnd)
}

// reader reads WebAssembly. Its first error stays, and every read after it
// gives zero, so a caller may look at err once, before it acts on what it read.
type reader struct {
	b   []byte
	pos int
	err error
}

func (r *reader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
	r.pos = len(r.b)
}

func (r *reader) peek() byte {
	if r.pos >= len(r.b) {
		return 0
	}
	return r.b[r.pos]
}

func (r *reader) byte() byte {
	if r.pos >= len(r.b) {
		r.fail(malformed("it ends in the middle"))
		return 0
	}
	r.pos++
	return r.b[r.pos-1]
}

func (r *reader) skip(n uint32) {
	if uint64(n) > uint64(len(r.b)-r.pos) {
		r.fail(malformed("it ends in the middle"))
		return
	}
	r.pos += int(n)
}

// leb reads a number of at most bits bits in LEB128, as the standard has it:
// at most ceil(bits/7) bytes, and in the last byte, the bits above the number
// are zero, or for a signed number copies of its sign.
func (r *reader) leb(bits uint, signed bool) uint64 {
	var v uint64
	for shift := uint(0); ; shift += 7 {
		b := r.byte()
		if r.err != nil {
			return 0
		}
		v |= uint64(b&0x7f) << shift
		if shift+7 >= bits { // the last byte there may be
			left := bits - shift // bits of the number in it
			extra := b & 0x7f >> left
			sign := b&(1<<(left-1)) != 0
			ok := b&0x80 == 0 && extra == 0
			if signed {
				ok = b&0x80 == 0 && (!sign && extra == 0 || sign && extra == 0x7f>>left)
			}
			if !ok {
				r.fail(malformed("a number of %d bits is too long", bits))
				return 0
			}
			if signed && sign && shift+left < 64 {
				v |= ^uint64(0) << (shift + left)
			}
			return v
		}
		if b&0x80 == 0 {
			if signed && b&0x40 != 0 {
				v |= ^uint64(0) << (shift + 7)
			}
			return v
		}
	}
}

func (r *reader) u32() uint32 { return uint32(r.leb(32, false)) }
func (r *reader) s32()        { r.leb(32, true) }
func (r *reader) s64()        { r.leb(64, true) }

// s33 reads a block type that is the index of a type. A negative one is
// refused: the types that are single bytes were read before.
func (r *reader) s33() uint32 {
	v := int64(r.leb(33, true))
	if v < 0 && r.err == nil {
		r.fail(refused(fmt.Sprintf("a block of type %d", v)))
	}
	return uint32(v)
}

func (r *reader) name() []byte {
	n := r.u32()
	start := r.pos
	r.skip(n)
	return r.b[start:r.pos]
}

func (r *reader) valueType() error {
	switch t := r.byte(); t {
	case i32, i64, f32, f64, funcref, externref:
	case v128:
		return refused("SIMD")
	default:
		if r.err == nil {
			return refused(fmt.Sprintf("values of type 0x%02x", t))
		}
	}
	return r.err
}

func appendU32(b []byte, v uint32) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func appendS64(b []byte, v int64) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v == 0 && c&0x40 == 0 || v == -1 && c&0x40 != 0 {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

func appendSection(b []byte, id byte, payload []byte) []byte {
	return append(appendU32(append(b, id), uint32(len(payload))), payload...)
}

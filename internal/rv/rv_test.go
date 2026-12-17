package rv

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

// A small assembler: enough to write the test programs.
const (
	zero = 0
	a0   = 10
	a1   = 11
	a2   = 12
	a7   = 17
	t0   = 5
	t1   = 6
	t2   = 7
)

func rType(f7, rs2, rs1, f3, rd, op uint32) uint32 {
	return f7<<25 | rs2<<20 | rs1<<15 | f3<<12 | rd<<7 | op
}
func iType(imm int32, rs1, f3, rd, op uint32) uint32 {
	return uint32(imm)&0xfff<<20 | rs1<<15 | f3<<12 | rd<<7 | op
}
func sType(imm int32, rs2, rs1, f3 uint32) uint32 {
	u := uint32(imm)
	return u>>5&0x7f<<25 | rs2<<20 | rs1<<15 | f3<<12 | u&0x1f<<7 | 0x23
}
func bType(imm int32, rs2, rs1, f3 uint32) uint32 {
	u := uint32(imm)
	return u>>12&1<<31 | u>>5&0x3f<<25 | rs2<<20 | rs1<<15 | f3<<12 | u>>1&0xf<<8 | u>>11&1<<7 | 0x63
}
func jal(rd uint32, imm int32) uint32 {
	u := uint32(imm)
	return u>>20&1<<31 | u>>1&0x3ff<<21 | u>>11&1<<20 | u>>12&0xff<<12 | rd<<7 | 0x6f
}
func addi(rd, rs1 uint32, imm int32) uint32 { return iType(imm, rs1, 0, rd, 0x13) }
func add(rd, rs1, rs2 uint32) uint32        { return rType(0, rs2, rs1, 0, rd, 0x33) }
func lui(rd uint32, imm uint32) uint32      { return imm<<12 | rd<<7 | 0x37 }
func lbu(rd, rs1 uint32, imm int32) uint32  { return iType(imm, rs1, 4, rd, 0x03) }
func sb(rs2, rs1 uint32, imm int32) uint32  { return sType(imm, rs2, rs1, 0) }
func bne(rs1, rs2 uint32, imm int32) uint32 { return bType(imm, rs2, rs1, 1) }
func beq(rs1, rs2 uint32, imm int32) uint32 { return bType(imm, rs2, rs1, 0) }

const ecall = 0x73

func program(words ...uint32) []byte {
	var out []byte
	for _, w := range words {
		out = binary.LittleEndian.AppendUint32(out, w)
	}
	return out
}

const base = 0x1000

func boot(t *testing.T, code []byte, input string) *Machine {
	t.Helper()
	m := &Machine{PC: base}
	if !m.Load(base, code) || !m.SetInput([]byte(input)) {
		t.Fatal("program does not fit")
	}
	return m
}

// sum adds 1..n in a loop and exits with the sum.
func sum(n int32) []byte {
	return program(
		addi(t0, zero, n), // counter
		addi(a0, zero, 0), // sum
		add(a0, a0, t0),   // loop:
		addi(t0, t0, -1),
		bne(t0, zero, -8),
		addi(a7, zero, CallExit),
		ecall,
	)
}

// shout adds 1 to every byte of the input, in place, and names it as output.
var shout = program(
	add(t1, zero, a0), // t1 = address of the input
	add(t2, zero, a1), // t2 = its length
	addi(t0, zero, 0), // i = 0
	beq(t0, t2, 28),   // loop: done when i == length
	add(a1, t1, t0),   //
	lbu(a0, a1, 0),    //
	addi(a0, a0, 1),   //
	sb(a0, a1, 0),     //
	addi(t0, t0, 1),   //
	jal(zero, -24),    //
	addi(a0, zero, 0), // done: exit code 0
	add(a1, zero, t1), // output address
	add(a2, zero, t2), // output length
	addi(a7, zero, CallExit),
	ecall,
)

func TestProgramsRun(t *testing.T) {
	m := boot(t, sum(100), "")
	m.Run(10_000)
	if m.Halt != Exited || m.Exit != 5050 {
		t.Errorf("sum: halt %d, exit %d, want exit 5050", m.Halt, m.Exit)
	}
	if m.Cycles != 2+3*100+2 {
		t.Errorf("sum took %d cycles, want %d", m.Cycles, 2+3*100+2)
	}

	m = boot(t, shout, "HAL")
	m.Run(10_000)
	if out, ok := m.Output(); m.Halt != Exited || m.Exit != 0 || !ok || string(out) != "IBM" {
		t.Errorf("shout: halt %d, exit %d, output %q (%v)", m.Halt, m.Exit, out, ok)
	}
}

func TestSameRunSameHashEveryStep(t *testing.T) {
	a, b, other := boot(t, shout, "serv"), boot(t, shout, "serv"), boot(t, shout, "sery")
	if a.Hash() == other.Hash() {
		t.Fatal("machines with different input start with the same hash")
	}
	for a.Halt == Running {
		a.Step()
		b.Step()
		other.Step()
		if a.Hash() != b.Hash() {
			t.Fatalf("cycle %d: two equal machines differ", a.Cycles)
		}
		if a.Hash() == other.Hash() {
			t.Fatalf("cycle %d: machines with different input have the same hash", a.Cycles)
		}
	}
	before := a.Hash()
	a.Step()
	if a.Hash() != before {
		t.Error("a halted machine changed")
	}
}

// Two nodes ran the same program; one of them is wrong from some step on.
// Asking only for hashes, a referee finds the first step they disagree on.
func TestDisagreementNarrowsToOneStep(t *testing.T) {
	const steps, cheatAt = 300, 137
	run := func(cheat bool, n uint64) [32]byte {
		m := boot(t, sum(100), "")
		for m.Cycles < n && m.Halt == Running {
			m.Step()
			if cheat && m.Cycles == cheatAt {
				m.X[a0] += 1 // the wrong node adds one coin to itself
			}
		}
		return m.Hash()
	}
	if run(false, steps) == run(true, steps) {
		t.Fatal("the wrong run ends in the right hash")
	}
	agree, differ, asked := uint64(0), uint64(steps), 0
	for differ-agree > 1 {
		middle := (agree + differ) / 2
		asked++
		if run(false, middle) == run(true, middle) {
			agree = middle
		} else {
			differ = middle
		}
	}
	if differ != cheatAt {
		t.Errorf("first step in dispute = %d, want %d", differ, cheatAt)
	}
	if asked > 9 {
		t.Errorf("asked %d times for %d steps, want at most 9", asked, steps)
	}
}

func TestFaultsAreTheSameEverywhere(t *testing.T) {
	cases := map[string]struct {
		code []byte
		want uint64
	}{
		"unknown instruction":  {program(0xffffffff), FaultInstr},
		"all zeros":            {program(0), FaultInstr},
		"ebreak":               {program(0x00100073), FaultInstr},
		"float instruction":    {program(0x00000053), FaultInstr},
		"load outside memory":  {program(addi(t0, zero, -1), lbu(a0, t0, 0)), FaultMemory},
		"store outside memory": {program(addi(t0, zero, -1), sb(a0, t0, 0)), FaultMemory},
		"unknown call":         {program(addi(a7, zero, 99), ecall), FaultCall},
		"jump to an odd place": {program(jal(zero, 6)), FaultPC},
	}
	for name, c := range cases {
		m := boot(t, c.code, "")
		m.Run(100)
		if m.Halt != c.want {
			t.Errorf("%s: halt %d, want %d", name, m.Halt, c.want)
		}
	}
}

func TestRegisterZeroStaysZero(t *testing.T) {
	m := boot(t, program(addi(zero, zero, 7), addi(a0, zero, 0), addi(a7, zero, CallExit), ecall), "")
	m.Run(10)
	if m.X[0] != 0 || m.Halt != Exited {
		t.Errorf("x0 = %d, halt %d", m.X[0], m.Halt)
	}
}

func TestMultiplyAndDivide(t *testing.T) {
	const minInt = uint64(1) << 63
	neg := func(v int64) uint64 { return uint64(v) }
	for _, c := range []struct {
		name string
		f3   uint32
		a, b uint64
		want uint64
	}{
		{"mul wraps", 0, 1 << 63, 2, 0},
		{"mulh of two negatives", 1, neg(-1), neg(-1), 0},
		{"mulh negative by positive", 1, neg(-2), 3, neg(-1)},
		{"mulhsu negative by large", 2, neg(-1), math.MaxUint64, neg(-1)},
		{"mulhu", 3, math.MaxUint64, math.MaxUint64, math.MaxUint64 - 1},
		{"div rounds to zero", 4, neg(-7), 2, neg(-3)},
		{"div by zero", 4, 5, 0, math.MaxUint64},
		{"div overflow", 4, minInt, neg(-1), minInt},
		{"divu by zero", 5, 5, 0, math.MaxUint64},
		{"rem takes the sign of the dividend", 6, neg(-7), 2, neg(-1)},
		{"rem by zero", 6, 5, 0, 5},
		{"rem overflow", 6, minInt, neg(-1), 0},
		{"remu by zero", 7, 5, 0, 5},
	} {
		// Through a real instruction, not the helper alone.
		m := boot(t, program(rType(1, t1, t0, c.f3, a0, 0x33)), "")
		m.X[t0], m.X[t1] = c.a, c.b
		m.Step()
		if m.X[a0] != c.want {
			t.Errorf("%s: got %#x, want %#x", c.name, m.X[a0], c.want)
		}
	}
	for _, c := range []struct {
		name string
		f3   uint32
		a, b uint64
		want uint64
	}{
		{"mulw sign-extends", 0, 0x7fffffff, 2, neg(-2)},
		{"divw by zero", 4, 5, 0, math.MaxUint64},
		{"divw overflow", 4, 0x80000000, 0xffffffff, neg(math.MinInt32)},
		{"divuw sign-extends", 5, 0xffffffff, 1, neg(-1)},
		{"remw by zero", 6, 0x80000005, 0, neg(math.MinInt32 + 5)},
		{"remuw by zero", 7, 0xffffffff, 0, neg(-1)},
		{"upper bits are ignored", 4, 0xdead_0000_0000_0008, 0xbeef_0000_0000_0002, 4},
	} {
		m := boot(t, program(rType(1, t1, t0, c.f3, a0, 0x3b)), "")
		m.X[t0], m.X[t1] = c.a, c.b
		m.Step()
		if m.X[a0] != c.want {
			t.Errorf("%s: got %#x, want %#x", c.name, m.X[a0], c.want)
		}
	}
}

func TestShiftsAndCompares(t *testing.T) {
	neg := func(v int64) uint64 { return uint64(v) }
	for _, c := range []struct {
		name string
		in   uint32
		a, b uint64
		want uint64
	}{
		{"sub", rType(0x20, t1, t0, 0, a0, 0x33), 3, 5, neg(-2)},
		{"sll by the low 6 bits", rType(0, t1, t0, 1, a0, 0x33), 1, 64 + 3, 8},
		{"srl", rType(0, t1, t0, 5, a0, 0x33), neg(-1), 60, 15},
		{"sra keeps the sign", rType(0x20, t1, t0, 5, a0, 0x33), neg(-16), 2, neg(-4)},
		{"slt signed", rType(0, t1, t0, 2, a0, 0x33), neg(-1), 1, 1},
		{"sltu unsigned", rType(0, t1, t0, 3, a0, 0x33), neg(-1), 1, 0},
		{"srai by 63", iType(0x400|63, t0, 5, a0, 0x13), 1 << 63, 0, neg(-1)},
		{"slli by 32", iType(32, t0, 1, a0, 0x13), 1, 0, 1 << 32},
		{"addiw wraps and sign-extends", iType(1, t0, 0, a0, 0x1b), 0x7fffffff, 0, neg(math.MinInt32)},
		{"sllw by the low 5 bits", rType(0, t1, t0, 1, a0, 0x3b), 1, 32 + 31, neg(math.MinInt32)},
		{"sraw", rType(0x20, t1, t0, 5, a0, 0x3b), 0x80000000, 4, neg(-0x8000000)},
		{"srlw", rType(0, t1, t0, 5, a0, 0x3b), 0x80000000, 4, 0x8000000},
		{"lui sign-extends", lui(a0, 0x80000), 0, 0, neg(math.MinInt32)},
	} {
		m := boot(t, program(c.in), "")
		m.X[t0], m.X[t1] = c.a, c.b
		m.Step()
		if m.Halt != Running || m.X[a0] != c.want {
			t.Errorf("%s: halt %d, got %#x, want %#x", c.name, m.Halt, m.X[a0], c.want)
		}
	}
}

func TestLoadsAndStores(t *testing.T) {
	m := &Machine{}
	// A value that crosses a page boundary.
	if !m.write(4*PageSize-3, 8, 0x8877665544332211) {
		t.Fatal("write refused")
	}
	for _, c := range []struct {
		f3   uint32
		want uint64
	}{
		{0, 0x11}, {1, 0x2211}, {2, 0x44332211}, {3, 0x8877665544332211},
		{4, 0x11}, {5, 0x2211}, {6, 0x44332211},
	} {
		m.PC, m.Halt = base, Running
		m.Load(base, program(iType(-3, t0, c.f3, a0, 0x03)))
		m.X[t0] = 4 * PageSize
		m.Step()
		if m.X[a0] != c.want {
			t.Errorf("load f3=%d: got %#x, want %#x", c.f3, m.X[a0], c.want)
		}
	}
	// Signed loads extend the sign.
	m.write(0x3000, 4, 0xfffffffe)
	m.PC = base
	m.Load(base, program(iType(0, t0, 2, a0, 0x03)))
	m.X[t0] = 0x3000
	m.Step()
	if int64(m.X[a0]) != -2 {
		t.Errorf("lw of 0xfffffffe = %d, want -2", int64(m.X[a0]))
	}
}

func TestMemoryRoot(t *testing.T) {
	var empty, touched, changed Machine
	if empty.MemoryRoot() != zeroHashes[TreeDepth] {
		t.Error("empty memory does not hash to the empty tree")
	}
	touched.Load(0x5000, make([]byte, 16)) // zeros: a page that exists but is empty
	if touched.MemoryRoot() != empty.MemoryRoot() {
		t.Error("a page of zeros hashes differently from a page never touched")
	}
	changed.Load(1<<AddrBits-1, []byte{1}) // the very last byte
	if changed.MemoryRoot() == empty.MemoryRoot() {
		t.Error("changing the last byte of memory does not change the root")
	}
	if empty.Load(1<<AddrBits-1, []byte{1, 2}) || empty.Load(1<<AddrBits, []byte{1}) {
		t.Error("Load accepted data past the end of memory")
	}
	// The order pages were made in does not matter.
	var x, y Machine
	x.Load(0x1000, []byte("a"))
	x.Load(0x9000, []byte("b"))
	y.Load(0x9000, []byte("b"))
	y.Load(0x1000, []byte("a"))
	if x.MemoryRoot() != y.MemoryRoot() || !bytes.Equal(x.pages[1].data[:1], []byte("a")) {
		t.Error("the root depends on the order pages were written in")
	}
}

func TestOutputMustBeMemoryTheMachineHas(t *testing.T) {
	m := boot(t, program(addi(a1, zero, -1), addi(a2, zero, 8), addi(a7, zero, CallExit), ecall), "")
	if _, ok := m.Output(); ok {
		t.Error("a running machine has output")
	}
	m.Run(10)
	if _, ok := m.Output(); ok || m.Halt != Exited {
		t.Errorf("output outside memory was returned (halt %d)", m.Halt)
	}
}

// checkProof rebuilds the root from a proof, the way the contract does.
func checkProof(proof []byte, leaf uint64) [32]byte {
	h := [32]byte(proof[:LeafSize])
	for i := range TreeDepth {
		sibling := [32]byte(proof[LeafSize*(1+i):])
		if leaf>>i&1 == 0 {
			h = pair(h, sibling)
		} else {
			h = pair(sibling, h)
		}
	}
	return h
}

func TestProofsLeadToTheRoot(t *testing.T) {
	m := boot(t, shout, "serv")
	m.Load(1<<AddrBits-7, []byte("the end"))
	root := m.MemoryRoot()
	for _, addr := range []uint64{0, base, base + 40, InputBase, 0x7000_0000, 1<<AddrBits - 1} {
		leaf := addr >> leafBits
		proof := m.Proof(leaf)
		if len(proof) != LeafSize*(1+TreeDepth) {
			t.Fatalf("proof of %#x is %d bytes", addr, len(proof))
		}
		if checkProof(proof, leaf) != root {
			t.Errorf("proof of %#x does not lead to the root", addr)
		}
		proof[addr%LeafSize] ^= 1
		if checkProof(proof, leaf) == root {
			t.Errorf("a changed leaf at %#x still leads to the root", addr)
		}
	}
}

func FuzzStepNeverPanics(f *testing.F) {
	f.Add(shout, []byte("in"))
	f.Add(sum(3), []byte{})
	f.Fuzz(func(t *testing.T, code, input []byte) {
		if len(code) > 4096 || len(input) > 4096 {
			return
		}
		a, b := &Machine{PC: base}, &Machine{PC: base}
		for _, m := range []*Machine{a, b} {
			m.Load(base, code)
			m.SetInput(input)
			m.Run(500)
			m.Witness()
		}
		if a.Hash() != b.Hash() {
			t.Fatal("the same program and input gave two different machines")
		}
	})
}

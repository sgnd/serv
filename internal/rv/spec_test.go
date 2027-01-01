package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"math/rand/v2"
	"testing"
)

// one runs a single instruction with t0 and t1 set and returns the machine.
func one(t *testing.T, in uint32, x5, x6 uint64) *Machine {
	t.Helper()
	m := boot(t, program(in), "")
	m.X[t0], m.X[t1] = x5, x6
	m.Step()
	return m
}

func TestLogicAndUpperImmediates(t *testing.T) {
	const a, b = 0b1100, 0b1010
	for _, c := range []struct {
		name string
		in   uint32
		want uint64
	}{
		{"xor", rType(0, t1, t0, 4, a0, 0x33), 0b0110},
		{"or", rType(0, t1, t0, 6, a0, 0x33), 0b1110},
		{"and", rType(0, t1, t0, 7, a0, 0x33), 0b1000},
		{"xori", iType(0b1010, t0, 4, a0, 0x13), 0b0110},
		{"ori", iType(0b1010, t0, 6, a0, 0x13), 0b1110},
		{"andi", iType(0b1010, t0, 7, a0, 0x13), 0b1000},
		{"slti with a negative constant", iType(-1, t0, 2, a0, 0x13), 0},
		{"sltiu compares the sign-extended constant unsigned", iType(-1, t0, 3, a0, 0x13), 1},
		{"auipc adds to the program counter", 0x00001517 /* auipc a0, 1 */, base + 0x1000},
		{"auipc with a negative constant", 0xfffff517 /* auipc a0, -1 */, base - 0x1000},
	} {
		if m := one(t, c.in, a, b); m.Halt != Running || m.X[a0] != c.want {
			t.Errorf("%s: halt %d, got %#x, want %#x", c.name, m.Halt, m.X[a0], c.want)
		}
	}
}

func TestBranches(t *testing.T) {
	neg := ^uint64(0) // -1 signed, the largest unsigned
	for _, c := range []struct {
		name  string
		f3    uint32
		a, b  uint64
		taken bool
	}{
		{"beq equal", 0, 5, 5, true}, {"beq different", 0, 5, 6, false},
		{"bne different", 1, 5, 6, true}, {"bne equal", 1, 5, 5, false},
		{"blt is signed", 4, neg, 1, true}, {"blt equal", 4, 1, 1, false},
		{"bge is signed", 5, 1, neg, true}, {"bge equal", 5, 1, 1, true}, {"bge less", 5, neg, 1, false},
		{"bltu is unsigned", 6, 1, neg, true}, {"bltu the other way", 6, neg, 1, false},
		{"bgeu is unsigned", 7, neg, 1, true}, {"bgeu equal", 7, 1, 1, true}, {"bgeu less", 7, 1, neg, false},
	} {
		want := uint64(base + 4)
		if c.taken {
			want = base + 64
		}
		if m := one(t, bType(64, t1, t0, c.f3), c.a, c.b); m.PC != want || m.Halt != Running {
			t.Errorf("%s: pc %#x, want %#x", c.name, m.PC, want)
		}
	}
	if m := one(t, bType(-64, t1, t0, 0), 1, 1); m.PC != base-64 {
		t.Errorf("a branch backwards went to %#x", m.PC)
	}
}

func TestJumpsLinkAndLand(t *testing.T) {
	m := one(t, jal(a0, 2048), 0, 0)
	if m.PC != base+2048 || m.X[a0] != base+4 {
		t.Errorf("jal: pc %#x, link %#x", m.PC, m.X[a0])
	}
	m = one(t, jal(a0, -8), 0, 0)
	if m.PC != base-8 || m.X[a0] != base+4 {
		t.Errorf("jal backwards: pc %#x, link %#x", m.PC, m.X[a0])
	}
	// jalr drops the lowest bit of the target, and reads rs1 before it writes rd.
	m = one(t, iType(5, t0, 0, t0, 0x67), 0x3000, 0)
	if m.PC != 0x3004 || m.X[t0] != base+4 {
		t.Errorf("jalr: pc %#x, link %#x", m.PC, m.X[t0])
	}
	m = one(t, iType(-4, t0, 0, a0, 0x67), 0x3000, 0)
	if m.PC != 0x2ffc {
		t.Errorf("jalr with a negative constant: pc %#x", m.PC)
	}
}

func TestStoresWriteTheirSizeOnly(t *testing.T) {
	const v = 0x1122334455667788
	for f3, want := range map[uint32]uint64{0: 0xffffffffffffff88, 1: 0xffffffffffff7788, 2: 0xffffffff55667788, 3: v} {
		m := boot(t, program(sType(8, t1, t0, f3)), "")
		m.Load(0x3000, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xee})
		m.X[t0], m.X[t1] = 0x3000, v
		m.Step()
		got, _ := m.read(0x3008, 8)
		before, _ := m.read(0x3000, 8)
		after, _ := m.read(0x3010, 1)
		if got != want || before != ^uint64(0) || after != 0xee || m.Halt != Running {
			t.Errorf("store f3=%d: wrote %#x, want %#x (neighbours %#x, %#x)", f3, got, want, before, after)
		}
	}
}

func TestUnsignedLoadsDoNotExtendTheSign(t *testing.T) {
	for f3, want := range map[uint32]uint64{
		0: 0xffffffffffffff80, 1: 0xffffffffffff8180, 2: 0xffffffff83828180,
		4: 0x80, 5: 0x8180, 6: 0x83828180,
	} {
		m := boot(t, program(iType(-8, t0, f3, a0, 0x03)), "")
		m.Load(0x3000, []byte{0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87})
		m.X[t0] = 0x3008
		m.Step()
		if m.X[a0] != want {
			t.Errorf("load f3=%d: got %#x, want %#x", f3, m.X[a0], want)
		}
	}
}

// A program that changes its own code runs the new code after fence.i, also
// when a copy of the machine has the page of the code too. What the fields of
// fence.i hold does not matter.
func TestChangedCodeRunsAfterFenceI(t *testing.T) {
	const (
		reserved = 0xffff970f // fence.i with rd (a4), rs1 and the constant set
		a4       = 14
	)
	for _, fence := range []uint32{0x0000100f, reserved} {
		code := []uint32{addi(a0, a0, 1), sType(0, t1, t0, 2), fence, jal(zero, -12)}
		for name, m := range map[string]*Machine{"bare": boot(t, program(code...), ""), "linux": linuxMachine(code...)} {
			m.X[t0], m.X[t1], m.X[a0], m.X[a4] = m.PC, uint64(addi(a0, a0, 100)), 0, 7
			m.Step()
			other := &Machine{Linux: m.Linux, PC: m.PC, X: m.X, threads: []thread{{}}}
			other.share(m)
			for range 4 {
				m.Step()
			}
			if m.Halt != Running || m.X[a0] != 101 || m.X[a4] != 7 {
				t.Errorf("%s, %#x: halt %d, a0 is %d, want 101; a4 is %d, want 7", name, fence, m.Halt, m.X[a0], m.X[a4])
			}
			if in, _ := other.read(m.X[t0], 4); uint32(in) != code[0] {
				t.Errorf("%s, %#x: the copy of the machine has the changed code %#x", name, fence, in)
			}
		}
	}
}

func TestEncodingsTheMachineDoesNotHave(t *testing.T) {
	for name, in := range map[string]uint32{
		"slli with bit 26 set":      iType(0x800|1, t0, 1, a0, 0x13),
		"srli with a stray bit":     iType(0x200|1, t0, 5, a0, 0x13),
		"slliw with shamt bit 5":    iType(32, t0, 1, a0, 0x1b),
		"srliw with a stray bit":    iType(0x200|1, t0, 5, a0, 0x1b),
		"add with funct7 0x21":      rType(0x21, t1, t0, 0, a0, 0x33),
		"addw with funct7 0x21":     rType(0x21, t1, t0, 0, a0, 0x3b),
		"sltw does not exist":       rType(0, t1, t0, 2, a0, 0x3b),
		"mulhw does not exist":      rType(1, t1, t0, 1, a0, 0x3b),
		"load with funct3 7":        iType(0, t0, 7, a0, 0x03),
		"store with funct3 4":       sType(0, t1, t0, 4),
		"branch with funct3 2":      bType(8, t1, t0, 2),
		"jalr with funct3 1":        iType(0, t0, 1, a0, 0x67),
		"fence with funct3 2":       0x0000200f,
		"csr instruction":           0x00101073,
		"compressed instruction":    0x00000001,
		"atomic instruction (lr.d)": 0x1002b52f,
	} {
		m := boot(t, program(in), "")
		m.X[t0], m.X[t1], m.X[a0] = 0x3000, 7, 99
		m.Step()
		if m.Halt != FaultInstr {
			t.Errorf("%s: halt %d, want a fault", name, m.Halt)
		}
		// A fault changes nothing but the halt code.
		if m.PC != base || m.Cycles != 0 || m.X[a0] != 99 {
			t.Errorf("%s: the fault moved the machine (pc %#x, cycles %d, a0 %d)", name, m.PC, m.Cycles, m.X[a0])
		}
	}
	// A jump into the middle of an instruction faults at once, without the link.
	for name, in := range map[string]uint32{"jal": jal(a0, 6), "jalr": iType(2, t0, 0, a0, 0x67), "branch": bType(6, t0, t0, 0)} {
		m := boot(t, program(in), "")
		m.X[t0], m.X[a0] = 0x3000, 99
		m.Step()
		if m.Halt != FaultPC || m.PC != base || m.Cycles != 0 || m.X[a0] != 99 {
			t.Errorf("%s to a misaligned place: halt %d, pc %#x, cycles %d, a0 %d", name, m.Halt, m.PC, m.Cycles, m.X[a0])
		}
	}
}

// judge takes one step the way contracts/ServStep.sol does: from the state
// and the proofs alone, never from the memory. It is here so that Witness is
// checked on every test run, also when no chain is at hand.
func judge(t *testing.T, state, proof []byte) [32]byte {
	t.Helper()
	const record = LeafSize * (1 + TreeDepth)
	m := &Machine{PC: binary.BigEndian.Uint64(state)}
	for i := range m.X {
		m.X[i] = binary.BigEndian.Uint64(state[8+8*i:])
	}
	m.Cycles = binary.BigEndian.Uint64(state[264:])
	m.Halt = binary.BigEndian.Uint64(state[272:])
	m.Exit = binary.BigEndian.Uint64(state[280:])
	root := [32]byte(state[288:])

	used := 0
	open := func(leaf uint64) {
		if len(proof) < (used+1)*record {
			t.Fatalf("the step needs record %d, the witness has %d bytes", used, len(proof))
		}
		rec := proof[used*record : (used+1)*record]
		if checkProof(rec, leaf) != root {
			t.Fatalf("record %d does not lead to the root", used)
		}
		m.Load(leaf<<leafBits, rec[:LeafSize]) // the judge knows this leaf and no other
		used++
	}
	// closeLeaf moves the root to what the record gives with the leaf as it is now.
	closeLeaf := func(n int, leaf uint64) {
		rec := append([]byte{}, proof[n*record:(n+1)*record]...)
		for i := range uint64(LeafSize) {
			b, _ := m.read(leaf<<leafBits+i, 1)
			rec[i] = byte(b)
		}
		root = checkProof(rec, leaf)
	}

	if m.Halt == Running && m.PC%4 == 0 && m.PC < 1<<AddrBits {
		open(m.PC >> leafBits)
		word, _ := m.read(m.PC, 4)
		in := uint32(word)
		opcode, f3 := in&0x7f, in>>12&7
		rs1, rs2 := m.X[in>>15&0x1f], m.X[in>>20&0x1f]
		load, store := opcode == 0x03 && f3 != 7, opcode == 0x23 && f3 <= 3
		addr := rs1 + sext(uint64(in>>20), 12)
		if store {
			addr = rs1 + sext(uint64(in>>25<<5|in>>7&0x1f), 12)
		}
		size := uint64(1) << (f3 & 3)
		if (load || store) && addr < 1<<AddrBits && size <= 1<<AddrBits-addr {
			first, last := addr>>leafBits, (addr+size-1)>>leafBits
			open(first)
			if store && last != first {
				m.write(addr, LeafSize-addr%LeafSize, rs2)
				closeLeaf(1, first)
			}
			if last != first {
				open(last)
			}
			m.Step()
			if store {
				closeLeaf(used-1, last)
				if last == first {
					closeLeaf(1, first)
				}
			}
		} else {
			m.Step()
		}
	} else {
		m.Step() // halted, or a program counter that faults: no memory is read
	}
	if len(proof) != used*record {
		t.Fatalf("the witness has %d bytes, the step used %d records", len(proof), used)
	}
	out := append([]byte{}, state[:288]...)
	binary.BigEndian.PutUint64(out, m.PC)
	for i, x := range m.X {
		binary.BigEndian.PutUint64(out[8+8*i:], x)
	}
	binary.BigEndian.PutUint64(out[264:], m.Cycles)
	binary.BigEndian.PutUint64(out[272:], m.Halt)
	binary.BigEndian.PutUint64(out[280:], m.Exit)
	return sha256.Sum256(append(out, root[:]...))
}

func TestWitnessIsEnoughToTakeTheStep(t *testing.T) {
	follow := func(name string, m *Machine, limit int) {
		t.Helper()
		for i := 0; i < limit; i++ {
			state, proof := m.Witness()
			halted := m.Halt != Running
			m.Step()
			if judge(t, state, proof) != m.Hash() {
				t.Fatalf("%s, step %d: a judge with only the witness ends in another machine", name, i)
			}
			if halted {
				return
			}
		}
	}
	follow("sum", boot(t, sum(10), ""), 100)
	follow("shout", boot(t, shout, "witness"), 200)

	// Loads and stores everywhere: inside a leaf, across leaves and pages,
	// over the instruction itself, at the end of memory and past it.
	rng := rand.New(rand.NewPCG(1, 2))
	places := []uint64{0x3000, 0x3000 + 29, 0x3fff, 0x3ffd, base, base - 3, base + 1, 1<<AddrBits - 8, 1<<AddrBits - 3, 1 << AddrBits}
	for range 400 {
		f3 := rng.Uint32N(8)
		imm := int32(rng.IntN(64)) - 32
		in := iType(imm, t0, f3, a0, 0x03)
		if rng.IntN(2) == 0 {
			in = sType(imm, t1, t0, f3)
		}
		m := boot(t, program(in, addi(a0, a0, 1)), "some input")
		m.Load(0x3000, []byte("0123456789abcdefghijklmnopqrstuvwxyz"))
		m.Load(0x3ff0, []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ"))
		m.X[t0], m.X[t1] = places[rng.IntN(len(places))]-uint64(int64(imm)), rng.Uint64()
		follow("memory", m, 3)
	}
	// The program counter at the edges.
	for _, pc := range []uint64{1<<AddrBits - 4, 1 << AddrBits, 2, ^uint64(0) - 3} {
		m := &Machine{PC: pc}
		m.Load(1<<AddrBits-4, program(addi(a0, a0, 1)))
		follow("edge of memory", m, 3)
	}
}

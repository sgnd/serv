// Package rv is serv's deterministic machine: a RISC-V computer (RV64IM)
// written from scratch. Given the same memory and input it takes the same
// steps on every node, and its whole state has one hash. Two nodes that
// disagree about a result can therefore narrow the disagreement down to one
// step, which is small enough to be checked again elsewhere.
//
// The machine has no clock, no random source and no devices. What it knows
// of the outside is its input; what it tells the outside is its output.
// A program that does something the machine does not allow is not an error
// of the node: the machine halts with a fault, the same way everywhere.
package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"math/bits"
	"slices"
)

const (
	PageSize  = 4096
	pageBits  = 12
	AddrBits  = 32 // the machine has 4 GiB of address space
	treeDepth = AddrBits - pageBits
)

// Why a machine halted.
const (
	Running        = 0
	Exited         = 1 // the program asked to stop; Machine.Exit holds its code
	FaultInstr     = 2 // an instruction the machine does not have
	FaultMemory    = 3 // an address outside the address space
	FaultPC        = 4 // a program counter that is not a multiple of 4
	FaultCall      = 5 // an environment call the machine does not have
	FaultOutOfFuel = 6 // more input was read or output written than allowed
)

// Environment calls: the number goes in a7, arguments in a0 and a1, the
// result comes back in a0.
const (
	CallExit   = 0 // a0: exit code
	CallOutput = 1 // a0: address, a1: length; appends to the output
	CallInput  = 2 // a0: address, a1: most bytes wanted; returns bytes copied
)

// MaxIO is the most bytes of input or output of one run.
const MaxIO = 1 << 20

// Machine is the whole computer. The zero value is a machine with empty
// memory, stopped at address 0. It is not safe for concurrent use.
type Machine struct {
	PC     uint64
	X      [32]uint64 // registers; X[0] is always zero
	Cycles uint64     // steps taken
	Halt   uint64     // Running, or why the machine halted
	Exit   uint64     // exit code when Halt is Exited

	Input  []byte // what is left for the program to read
	Output []byte // what the program wrote

	pages map[uint64]*[PageSize]byte
}

// zeroHashes[i] is the root of an empty subtree of height i; height 0 is one
// empty page.
var zeroHashes = func() (z [treeDepth + 1][32]byte) {
	z[0] = sha256.Sum256(make([]byte, PageSize))
	for i := 1; i <= treeDepth; i++ {
		z[i] = pair(z[i-1], z[i-1])
	}
	return z
}()

func pair(a, b [32]byte) [32]byte {
	var buf [64]byte
	copy(buf[:32], a[:])
	copy(buf[32:], b[:])
	return sha256.Sum256(buf[:])
}

// Load copies data into memory at addr. It reports false when the data does
// not fit the address space.
func (m *Machine) Load(addr uint64, data []byte) bool {
	if addr >= 1<<AddrBits || uint64(len(data)) > 1<<AddrBits-addr {
		return false
	}
	for i, b := range data {
		m.page(addr + uint64(i))[(addr+uint64(i))%PageSize] = b
	}
	return true
}

// page returns the page that holds addr, making it when it does not exist.
func (m *Machine) page(addr uint64) *[PageSize]byte {
	n := addr >> pageBits
	p := m.pages[n]
	if p == nil {
		if m.pages == nil {
			m.pages = make(map[uint64]*[PageSize]byte)
		}
		p = new([PageSize]byte)
		m.pages[n] = p
	}
	return p
}

// MemoryRoot is the root of a Merkle tree over all pages of the address
// space. A page of zeros and a page that was never touched hash the same.
func (m *Machine) MemoryRoot() [32]byte {
	numbers := make([]uint64, 0, len(m.pages))
	for n := range m.pages {
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	return m.subtree(numbers, treeDepth, 0)
}

// subtree hashes the subtree of this height whose first page is first.
// numbers are the existing pages inside it, sorted.
func (m *Machine) subtree(numbers []uint64, height int, first uint64) [32]byte {
	if len(numbers) == 0 {
		return zeroHashes[height]
	}
	if height == 0 {
		return sha256.Sum256(m.pages[numbers[0]][:])
	}
	middle := first + 1<<(height-1)
	split, _ := slices.BinarySearch(numbers, middle)
	return pair(m.subtree(numbers[:split], height-1, first), m.subtree(numbers[split:], height-1, middle))
}

// Hash is the hash of the whole machine: registers, memory, what is left of
// the input and what was written. Equal hashes mean equal machines.
func (m *Machine) Hash() [32]byte {
	h := sha256.New()
	var w [8]byte
	put := func(v uint64) {
		binary.BigEndian.PutUint64(w[:], v)
		h.Write(w[:])
	}
	put(m.PC)
	for _, x := range m.X {
		put(x)
	}
	put(m.Cycles)
	put(m.Halt)
	put(m.Exit)
	root := m.MemoryRoot()
	h.Write(root[:])
	in, out := sha256.Sum256(m.Input), sha256.Sum256(m.Output)
	put(uint64(len(m.Input)))
	h.Write(in[:])
	put(uint64(len(m.Output)))
	h.Write(out[:])
	return [32]byte(h.Sum(nil))
}

// Run steps the machine until it halts or has taken limit more steps.
func (m *Machine) Run(limit uint64) {
	for ; limit > 0 && m.Halt == Running; limit-- {
		m.Step()
	}
}

func (m *Machine) fault(why uint64) { m.Halt = why }

// read returns size bytes at addr, little endian.
func (m *Machine) read(addr uint64, size uint64) (uint64, bool) {
	if addr >= 1<<AddrBits || size > 1<<AddrBits-addr {
		return 0, false
	}
	var v uint64
	for i := range size {
		a := addr + i
		if p := m.pages[a>>pageBits]; p != nil {
			v |= uint64(p[a%PageSize]) << (8 * i)
		}
	}
	return v, true
}

func (m *Machine) write(addr, size, v uint64) bool {
	if addr >= 1<<AddrBits || size > 1<<AddrBits-addr {
		return false
	}
	for i := range size {
		a := addr + i
		m.page(a)[a%PageSize] = byte(v >> (8 * i))
	}
	return true
}

func sext(v uint64, bitsWide uint) uint64 {
	shift := 64 - bitsWide
	return uint64(int64(v<<shift) >> shift)
}

func sext32(v uint64) uint64 { return uint64(int64(int32(uint32(v)))) }

// Step takes one step: it runs the instruction at PC. A halted machine does
// not change.
func (m *Machine) Step() {
	if m.Halt != Running {
		return
	}
	if m.PC%4 != 0 {
		m.fault(FaultPC)
		return
	}
	word, ok := m.read(m.PC, 4)
	if !ok {
		m.fault(FaultMemory)
		return
	}
	in := uint32(word)
	var (
		opcode = in & 0x7f
		rd     = in >> 7 & 0x1f
		f3     = in >> 12 & 7
		rs1    = m.X[in>>15&0x1f]
		rs2    = m.X[in>>20&0x1f]
		f7     = in >> 25
		immI   = sext(uint64(in>>20), 12)
		immS   = sext(uint64(in>>25<<5|in>>7&0x1f), 12)
		immB   = sext(uint64(in>>31<<12|in>>7&1<<11|in>>25&0x3f<<5|in>>8&0xf<<1), 13)
		immU   = sext32(uint64(in &^ 0xfff))
		immJ   = sext(uint64(in>>31<<20|in>>12&0xff<<12|in>>20&1<<11|in>>21&0x3ff<<1), 21)
	)
	next := m.PC + 4
	var result uint64
	writes := true // whether rd takes result

	switch opcode {
	case 0x37: // LUI
		result = immU
	case 0x17: // AUIPC
		result = m.PC + immU
	case 0x6f: // JAL
		result, next = next, m.PC+immJ
	case 0x67: // JALR
		if f3 != 0 {
			m.fault(FaultInstr)
			return
		}
		result, next = next, (rs1+immI)&^1
	case 0x63: // branches
		writes = false
		var taken bool
		switch f3 {
		case 0:
			taken = rs1 == rs2
		case 1:
			taken = rs1 != rs2
		case 4:
			taken = int64(rs1) < int64(rs2)
		case 5:
			taken = int64(rs1) >= int64(rs2)
		case 6:
			taken = rs1 < rs2
		case 7:
			taken = rs1 >= rs2
		default:
			m.fault(FaultInstr)
			return
		}
		if taken {
			next = m.PC + immB
		}
	case 0x03: // loads
		if f3 == 7 {
			m.fault(FaultInstr)
			return
		}
		size := uint64(1) << (f3 & 3)
		v, ok := m.read(rs1+immI, size)
		if !ok {
			m.fault(FaultMemory)
			return
		}
		if f3 < 4 { // signed
			v = sext(v, uint(size*8))
		}
		result = v
	case 0x23: // stores
		writes = false
		if f3 > 3 {
			m.fault(FaultInstr)
			return
		}
		if !m.write(rs1+immS, 1<<f3, rs2) {
			m.fault(FaultMemory)
			return
		}
	case 0x13: // arithmetic with a constant
		v, ok := alu(f3, f7&^1, rs1, immI, immI&0x3f, true)
		if !ok {
			m.fault(FaultInstr)
			return
		}
		result = v
	case 0x1b: // the same on 32 bits
		v, ok := alu32(f3, f7, rs1, immI, immI&0x1f, true)
		if !ok {
			m.fault(FaultInstr)
			return
		}
		result = v
	case 0x33: // arithmetic with a register
		var v uint64
		var ok bool
		if f7 == 1 {
			v, ok = muldiv(f3, rs1, rs2), true
		} else {
			v, ok = alu(f3, f7, rs1, rs2, rs2&0x3f, false)
		}
		if !ok {
			m.fault(FaultInstr)
			return
		}
		result = v
	case 0x3b: // the same on 32 bits
		var v uint64
		var ok bool
		if f7 == 1 {
			v, ok = muldiv32(f3, rs1, rs2)
		} else {
			v, ok = alu32(f3, f7, rs1, rs2, rs2&0x1f, false)
		}
		if !ok {
			m.fault(FaultInstr)
			return
		}
		result = v
	case 0x0f: // FENCE: one hart, nothing to order
		writes = false
	case 0x73: // ECALL is the only system instruction
		if in != 0x73 {
			m.fault(FaultInstr)
			return
		}
		writes = false
		if !m.call() {
			return
		}
	default:
		m.fault(FaultInstr)
		return
	}
	if writes && rd != 0 {
		m.X[rd] = result
	}
	m.PC = next
	m.Cycles++
}

// alu runs the base integer operations. With a constant operand there is no
// subtraction, and the shift distance sits in the constant.
func alu(f3, f7 uint32, a, b, shamt uint64, constant bool) (uint64, bool) {
	switch f3 {
	case 0:
		switch {
		case constant || f7 == 0:
			return a + b, true
		case f7 == 0x20:
			return a - b, true
		}
	case 1:
		if f7 == 0 {
			return a << shamt, true
		}
	case 2:
		if constant || f7 == 0 {
			return b2u(int64(a) < int64(b)), true
		}
	case 3:
		if constant || f7 == 0 {
			return b2u(a < b), true
		}
	case 4:
		if constant || f7 == 0 {
			return a ^ b, true
		}
	case 5:
		switch f7 {
		case 0:
			return a >> shamt, true
		case 0x20:
			return uint64(int64(a) >> shamt), true
		}
	case 6:
		if constant || f7 == 0 {
			return a | b, true
		}
	case 7:
		if constant || f7 == 0 {
			return a & b, true
		}
	}
	return 0, false
}

func alu32(f3, f7 uint32, a, b, shamt uint64, constant bool) (uint64, bool) {
	x := uint32(a)
	switch f3 {
	case 0:
		switch {
		case constant || f7 == 0:
			return sext32(uint64(x + uint32(b))), true
		case f7 == 0x20:
			return sext32(uint64(x - uint32(b))), true
		}
	case 1:
		if f7 == 0 {
			return sext32(uint64(x << shamt)), true
		}
	case 5:
		switch f7 {
		case 0:
			return sext32(uint64(x >> shamt)), true
		case 0x20:
			return uint64(int64(int32(x) >> shamt)), true
		}
	}
	return 0, false
}

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// muldiv is the M extension. Division by zero and overflow do not trap:
// the specification gives them fixed results.
func muldiv(f3 uint32, a, b uint64) uint64 {
	sa, sb := int64(a), int64(b)
	switch f3 {
	case 0: // MUL
		return a * b
	case 1: // MULH
		hi, _ := bits.Mul64(a, b)
		if sa < 0 {
			hi -= b
		}
		if sb < 0 {
			hi -= a
		}
		return hi
	case 2: // MULHSU
		hi, _ := bits.Mul64(a, b)
		if sa < 0 {
			hi -= b
		}
		return hi
	case 3: // MULHU
		hi, _ := bits.Mul64(a, b)
		return hi
	case 4: // DIV
		switch {
		case b == 0:
			return ^uint64(0)
		case sa == -1<<63 && sb == -1:
			return a
		}
		return uint64(sa / sb)
	case 5: // DIVU
		if b == 0 {
			return ^uint64(0)
		}
		return a / b
	case 6: // REM
		switch {
		case b == 0:
			return a
		case sa == -1<<63 && sb == -1:
			return 0
		}
		return uint64(sa % sb)
	default: // REMU
		if b == 0 {
			return a
		}
		return a % b
	}
}

func muldiv32(f3 uint32, a, b uint64) (uint64, bool) {
	x, y := uint32(a), uint32(b)
	sx, sy := int32(x), int32(y)
	switch f3 {
	case 0: // MULW
		return sext32(uint64(x * y)), true
	case 4: // DIVW
		switch {
		case y == 0:
			return ^uint64(0), true
		case sx == -1<<31 && sy == -1:
			return sext32(uint64(x)), true
		}
		return uint64(int64(sx / sy)), true
	case 5: // DIVUW
		if y == 0 {
			return ^uint64(0), true
		}
		return sext32(uint64(x / y)), true
	case 6: // REMW
		switch {
		case y == 0:
			return sext32(uint64(x)), true
		case sx == -1<<31 && sy == -1:
			return 0, true
		}
		return uint64(int64(sx % sy)), true
	case 7: // REMUW
		if y == 0 {
			return sext32(uint64(x)), true
		}
		return sext32(uint64(x % y)), true
	}
	return 0, false
}

// call runs an environment call. It reports false when the machine halted
// and the step must not move on.
func (m *Machine) call() bool {
	a0, a1 := m.X[10], m.X[11]
	switch m.X[17] {
	case CallExit:
		m.Halt, m.Exit = Exited, a0
		m.Cycles++
		return false
	case CallOutput:
		if a1 > MaxIO || uint64(len(m.Output))+a1 > MaxIO {
			m.fault(FaultOutOfFuel)
			return false
		}
		if a0 >= 1<<AddrBits || a1 > 1<<AddrBits-a0 {
			m.fault(FaultMemory)
			return false
		}
		for i := range a1 {
			b, _ := m.read(a0+i, 1) // in range: checked above
			m.Output = append(m.Output, byte(b))
		}
	case CallInput:
		n := min(a1, uint64(len(m.Input)))
		if a0 >= 1<<AddrBits || n > 1<<AddrBits-a0 {
			m.fault(FaultMemory)
			return false
		}
		m.Load(a0, m.Input[:n]) // in range: checked above
		m.Input = m.Input[n:]
		m.X[10] = n
	default:
		m.fault(FaultCall)
		return false
	}
	return true
}

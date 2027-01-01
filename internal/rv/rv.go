// Package rv is serv's deterministic machine: a RISC-V computer (RV64IM and
// fence.i) written from scratch. Given the same memory it takes the same steps on
// every node, and its whole state has one hash. Two nodes that disagree
// about a result can therefore narrow the disagreement down to one step, and
// one step is small enough for a contract to run again: contracts/ServStep.sol
// is this file's Step in Solidity, and the two must never differ.
//
// The machine has no clock, no random source and no devices. Its input is
// placed in memory before it starts; its output is the part of memory it
// names when it exits. A program that does something the machine does not
// allow is not an error of the node: the machine halts with a fault, the
// same way everywhere.
package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"math/bits"
	"slices"
	"sync/atomic"
)

const (
	PageSize = 4096
	pageBits = 12
	AddrBits = 32 // the machine has 4 GiB of address space

	// Memory is hashed as a Merkle tree whose leaves are 32 bytes of memory,
	// unhashed. A page is a subtree of height pageHeight.
	LeafSize   = 32
	leafBits   = 5
	TreeDepth  = AddrBits - leafBits
	pageHeight = pageBits - leafBits

	// InputBase is where the input of a run is placed.
	InputBase = 0x4000_0000
	// MaxIO is the most bytes of input or output of one run.
	MaxIO = 1 << 20
	// StateSize is the length of the bytes that Hash hashes.
	StateSize = 8*(1+32+3) + 32
)

// Why a machine halted.
const (
	Running     = 0
	Exited      = 1 // the program asked to stop; Machine.Exit holds its code
	FaultInstr  = 2 // an instruction the machine does not have
	FaultMemory = 3 // an address outside the address space
	FaultPC     = 4 // a program counter that is not a multiple of 4
	FaultCall   = 5 // an environment call the machine does not have

	// FaultDeadlock is for Linux mode: every thread waits for another.
	FaultDeadlock = 6

	// FaultRoom is for Linux mode: the program took more memory than it may.
	FaultRoom = 8
)

// CallExit is the only environment call: a7 = 0, a0 = exit code, and the
// output is the a2 bytes of memory at a1.
const CallExit = 0

// Machine is the whole computer. The zero value is a machine with empty
// memory, stopped at address 0. It is not safe for concurrent use.
type Machine struct {
	PC     uint64
	X      [32]uint64 // registers; X[0] is always zero
	Cycles uint64     // steps taken
	Halt   uint64     // Running, or why the machine halted
	Exit   uint64     // exit code when Halt is Exited

	// Linux turns on Linux mode (see linux.go). It is set by LoadELF.
	Linux bool
	F     [32]uint64 // floating point registers, in Linux mode
	FCSR  uint64     // floating point control register, in Linux mode

	again    bool     // the system call of the running thread waits, and is made once more
	threads  []thread // Linux mode: all threads; the running one's registers are above
	current  int      // index of the running thread
	ran      uint64   // steps the running thread took in this turn
	skipped  uint64   // nanoseconds the clock jumped while every thread slept
	resched  bool     // the running thread gives up its turn after this step
	reserved uint64   // address of the last load-reserved plus one, or 0
	kept     uint64   // bytes of files kept since the run or the request began
	// Room is the most pages of memory the program may take; 0 is no limit.
	Room int
	// Folder is the folder a program in Linux mode is in: a clean name
	// without "/" in front, so "" is the top.
	Folder string
	// Files is where a program in Linux mode keeps its files; nil is no files.
	Files Files
	// Service answers what the program sends to a port of its own computer
	// it connected to; see net.go. Nil: nothing listens anywhere.
	Service Service
	// Front is the port requests from outside go to; 0: FrontPort, or where
	// the program listens.
	Front uint64
	// FilesLost counts files whose content could not be kept.
	FilesLost uint64
	digests   map[content][32]byte // of what is open and cannot change; only to save work
	input     []byte               // what standard input gives
	inputRead uint64               // how much of it was read
	alarms    bool                 // some process may have an alarm
	signalfds bool                 // some socket may read signals
	Keeps     uint64               // the most bytes of files it may have kept; 0: MaxKept
	locals    uint64               // how many local sockets had a name so far
	made      []string             // folders the program made, in order: they are there when they are empty too
	output    []byte               // what was written to standard output, and to standard error
	errors    []byte
	randoms   uint64     // blocks of "random" bytes handed out
	arriving  *socket    // the connection Deliver made, until the program accepts it
	response  []byte     // what the program wrote to the last connection it closed
	processes []*process // in the order they were started; see processes.go
	process   *process   // the one whose turn it is
	others    int        // pages of memory the others have
	saved     int        // how many pages of all processes are there twice or more, and take no room
	looks     uint64     // counts calls of objects
	grown     uint64     // see grew
	settle    uint64     // until when the containers may take to start; see settling
	exits     []exit     // how containers ended, for Containers only; never changed in place
	patience  uint64     // until when the client waits before it ends its request; see rest
	dialed    uint64     // connections that were given a port
	epoch     uint64     // nanoseconds the wall clock is ahead of the clock that counts

	// OnUnknownCall, when set, is told of system calls the machine does not
	// know. It is for finding out what a program needs; it must not change
	// the machine.
	OnUnknownCall func(number uint64)

	// Printed, when set, is given what the program writes to standard output
	// and standard error, as it writes it. Of one call it gets MaxIO bytes at
	// most. It must not change the machine, and is no part of its hash.
	Printed func(toErrors bool, text []byte)

	common *common // memory processes share for good; nil: there was never any
	pages  map[uint64]*page
	mine   map[uint64]bool // the pages no copy of this machine shares: they can be written to as they are
	lent   map[uint64]bool // the pages another process shares since one started the other
	// near remembers where pages are: looking one up in the map for every
	// instruction would take most of the time. It holds nothing that pages
	// does not, and is emptied when a page goes away.
	near [256]struct {
		number uint64 // of the page, plus one; 0 is an empty place
		page   *page
		writes bool // it is mine, and its root was forgotten
	}
}

// page is a piece of memory. Copies of a machine share their pages until
// one of them writes.
type page struct {
	data [PageSize]byte
	root atomic.Pointer[[32]byte] // of data, or nil when it is not known
}

// hash is the root over the leaves of the page.
func (p *page) hash() [32]byte {
	if known := p.root.Load(); known != nil {
		return *known
	}
	root := hashRange(p.data[:])
	p.root.Store(&root)
	return root
}

// at is the page that holds addr, or nil when there is none.
func (m *Machine) at(addr uint64) *page {
	n := addr >> pageBits
	e := &m.near[n%uint64(len(m.near))]
	if e.number == n+1 {
		return e.page
	}
	pages, _ := m.where(n)
	p := pages[n]
	if p != nil {
		e.number, e.page, e.writes = n+1, p, false
	}
	return p
}

// zeroHashes[i] is the root of an empty subtree of height i; height 0 is one
// leaf of zeros.
var zeroHashes = func() (z [TreeDepth + 1][32]byte) {
	for i := 1; i <= TreeDepth; i++ {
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
	for len(data) > 0 {
		n := copy(m.page(addr).data[addr%PageSize:], data)
		data, addr = data[n:], addr+uint64(n)
	}
	return true
}

// SetInput places the input of the run in memory and tells the program
// where: a0 holds its address and a1 its length.
func (m *Machine) SetInput(input []byte) bool {
	if len(input) > MaxIO {
		return false
	}
	m.Load(InputBase, input) // fits: checked above
	m.X[10], m.X[11] = InputBase, uint64(len(input))
	return true
}

// Output returns what a program that exited named as its output. It reports
// false when the machine has not exited or the program named memory it does
// not have or more than MaxIO bytes.
func (m *Machine) Output() ([]byte, bool) {
	addr, n := m.X[11], m.X[12]
	if m.Halt != Exited || n > MaxIO || addr >= 1<<AddrBits || n > 1<<AddrBits-addr {
		return nil, false
	}
	out := make([]byte, n)
	for i := range out {
		v, _ := m.read(addr+uint64(i), 1) // in range: checked above
		out[i] = byte(v)
	}
	return out, true
}

// page returns the page that holds addr to write to it, making it when it
// does not exist, and a copy of it when another machine has it too.
func (m *Machine) page(addr uint64) *page {
	n := addr >> pageBits
	e := &m.near[n%uint64(len(m.near))]
	if e.number == n+1 && e.writes {
		return e.page
	}
	pages, mine := m.where(n)
	p := pages[n]
	if p == nil && m.Halt == FaultRoom { // whatever the call that ended the machine still writes, it makes nothing
		return new(page)
	}
	if p == nil || !mine[n] {
		fresh := new(page)
		if p != nil { // paid for by whoever made the copy of the machine
			fresh.data = p.data
			if m.lent[n] { // and this one by who writes to what processes share
				m.Cycles += PageSteps
				m.unshare(n)
			}
		} else if m.Linux {
			m.Cycles += PageSteps
		}
		if pages == nil {
			pages = make(map[uint64]*page)
			m.pages = pages
		}
		if mine == nil {
			mine = make(map[uint64]bool)
			m.mine = mine
		}
		p = fresh
		pages[n], mine[n] = p, true
		if m.Room > 0 && m.Pages() > m.Room && m.Halt == Running {
			m.Halt = FaultRoom
		}
	}
	p.root.Store(nil)
	e.number, e.page, e.writes = n+1, p, true
	return p
}

// bytes copies n bytes of memory at addr, which must be in memory.
func (m *Machine) bytes(addr, n uint64) []byte {
	out := make([]byte, n)
	for rest := out; len(rest) > 0; {
		size := min(uint64(len(rest)), PageSize-addr%PageSize)
		if p := m.at(addr); p != nil {
			copy(rest[:size], p.data[addr%PageSize:])
		}
		rest, addr = rest[size:], addr+size
	}
	return out
}

// share gives m the memory of from. Both go on with it: whoever writes to a
// page first takes a copy of it.
func (m *Machine) share(from *Machine) {
	m.pages, m.mine = maps.Clone(from.pages), nil
	from.mine = nil
	m.common = from.common.clone()
	clear(m.near[:])
	clear(from.near[:])
}

func (m *Machine) pageNumbers() []uint64 {
	return slices.Sorted(maps.Keys(m.pages))
}

// MemoryRoot is the root of the Merkle tree over the whole address space.
// Memory of zeros and memory that was never touched hash the same.
func (m *Machine) MemoryRoot() [32]byte {
	clear(m.near[:]) // a write after this forgets the root of its page again
	return m.node(m.pageNumbers(), TreeDepth, 0)
}

// node is the hash of the node at this height (0 is a leaf) and index.
// numbers are the existing pages, sorted.
func (m *Machine) node(numbers []uint64, height int, index uint64) [32]byte {
	if height >= pageHeight {
		first := index << (height - pageHeight)
		from, _ := slices.BinarySearch(numbers, first)
		to, _ := slices.BinarySearch(numbers, first+1<<(height-pageHeight))
		return m.subtree(numbers[from:to], height-pageHeight, first)
	}
	p := m.pages[index>>(pageHeight-height)]
	if p == nil {
		return zeroHashes[height]
	}
	start := index & (1<<(pageHeight-height) - 1) << height * LeafSize
	return hashRange(p.data[start : start+LeafSize<<height])
}

// subtree hashes the subtree of pages of this height whose first page is
// first. numbers are the existing pages inside it, sorted.
func (m *Machine) subtree(numbers []uint64, height int, first uint64) [32]byte {
	if len(numbers) == 0 {
		return zeroHashes[height+pageHeight]
	}
	if height == 0 {
		return m.pages[numbers[0]].hash()
	}
	middle := first + 1<<(height-1)
	split, _ := slices.BinarySearch(numbers, middle)
	return pair(m.subtree(numbers[:split], height-1, first), m.subtree(numbers[split:], height-1, middle))
}

// hashRange is the root over a power-of-two run of leaves.
func hashRange(b []byte) [32]byte {
	if len(b) == LeafSize {
		return [32]byte(b)
	}
	return pair(hashRange(b[:len(b)/2]), hashRange(b[len(b)/2:]))
}

// Proof is what shows the content of one leaf of memory to someone who
// holds only the root: the leaf, then its sibling at every height.
func (m *Machine) Proof(leaf uint64) []byte {
	clear(m.near[:]) // as in MemoryRoot: it makes roots of pages
	numbers := m.pageNumbers()
	value := m.node(numbers, 0, leaf)
	out := append(make([]byte, 0, LeafSize*(1+TreeDepth)), value[:]...)
	for h := range TreeDepth {
		sibling := m.node(numbers, h, leaf>>h^1)
		out = append(out, sibling[:]...)
	}
	return out
}

// State is the machine without its memory, which is present as its root.
// These are the bytes a contract is given to judge one step.
func (m *Machine) State() []byte {
	out := make([]byte, 0, StateSize)
	out = binary.BigEndian.AppendUint64(out, m.PC)
	for _, x := range m.X {
		out = binary.BigEndian.AppendUint64(out, x)
	}
	out = binary.BigEndian.AppendUint64(out, m.Cycles)
	out = binary.BigEndian.AppendUint64(out, m.Halt)
	out = binary.BigEndian.AppendUint64(out, m.Exit)
	root := m.MemoryRoot()
	return append(out, root[:]...)
}

// Hash is the hash of the whole machine. Equal hashes mean equal machines.
func (m *Machine) Hash() [32]byte {
	state := m.State()
	if m.Linux { // what Linux mode adds to the machine
		for _, f := range m.F {
			state = binary.BigEndian.AppendUint64(state, f)
		}
		state = binary.BigEndian.AppendUint64(state, m.FCSR)
		for _, v := range []uint64{uint64(m.current), m.ran, m.skipped, m.reserved, b2u(m.alarms), b2u(m.signalfds), m.locals, uint64(len(m.threads))} {
			state = binary.BigEndian.AppendUint64(state, v)
		}
		for i := range m.threads {
			t := &m.threads[i]
			if i == m.current { // its registers are the machine's, hashed above
				for _, v := range []uint64{b2u(t.dead), b2u(t.blocked), t.futex, t.deadline, t.clearTID, b2u(t.again), b2u(t.waiting), t.until} {
					state = binary.BigEndian.AppendUint64(state, v)
				}
				state = m.hashSignals(state, t)
				continue
			}
			state = binary.BigEndian.AppendUint64(state, t.pc)
			for _, v := range t.x {
				state = binary.BigEndian.AppendUint64(state, v)
			}
			for _, v := range t.f {
				state = binary.BigEndian.AppendUint64(state, v)
			}
			for _, v := range []uint64{t.fcsr, b2u(t.dead), b2u(t.blocked), t.futex, t.deadline, t.clearTID, b2u(t.again), b2u(t.waiting), t.until} {
				state = binary.BigEndian.AppendUint64(state, v)
			}
			state = m.hashSignals(state, t)
		}
		state = append(m.hashProcesses(state), "linux"...)
	}
	return sha256.Sum256(state)
}

// Witness is what a judge needs to take the next step without the memory:
// the state, and proofs of the leaves of memory the step touches, in the
// order the step touches them (the instruction, then the data). A proof of
// a later leaf is against the memory as the earlier writes of the same step
// left it.
func (m *Machine) Witness() (state, proof []byte) {
	if m.Linux { // the judge on the chain does not know Linux mode
		panic("rv: no witness for a machine in Linux mode")
	}
	state = m.State()
	if m.Halt != Running || m.PC%4 != 0 || m.PC >= 1<<AddrBits {
		return state, nil
	}
	proof = m.Proof(m.PC >> leafBits)
	word, _ := m.read(m.PC, 4) // in range: checked above
	in := uint32(word)
	opcode, f3 := in&0x7f, in>>12&7
	rs1, rs2 := m.X[in>>15&0x1f], m.X[in>>20&0x1f]
	var addr uint64
	store := false
	switch {
	case opcode == 0x03 && f3 != 7:
		addr = rs1 + sext(uint64(in>>20), 12)
	case opcode == 0x23 && f3 <= 3:
		addr, store = rs1+sext(uint64(in>>25<<5|in>>7&0x1f), 12), true
	default:
		return state, proof
	}
	size := uint64(1) << (f3 & 3)
	if addr >= 1<<AddrBits || size > 1<<AddrBits-addr {
		return state, proof
	}
	first, last := addr>>leafBits, (addr+size-1)>>leafBits
	proof = append(proof, m.Proof(first)...)
	if last == first {
		return state, proof
	}
	after := m
	if store { // the second leaf is proven after the first was written
		after = &Machine{}
		after.share(m)
		after.write(addr, LeafSize-addr%LeafSize, rs2)
	}
	return state, append(proof, after.Proof(last)...)
}

// short holds what every instruction of 16 bits stands for, or 0 for one the
// machine does not have.
var short = func() (t [1 << 16]uint32) {
	for c := range t {
		if in, ok := expand(uint16(c)); ok {
			t[c] = in
		}
	}
	return t
}()

// Run steps the machine until it halts or has taken limit more steps.
// RunUntil runs until the machine halts or has taken this many steps in
// all. In Linux mode the bytes a system call moves count as steps too.
func (m *Machine) RunUntil(steps uint64) {
	for m.Halt == Running && m.Cycles < steps {
		m.Step()
	}
}

func (m *Machine) Run(limit uint64) {
	for ; limit > 0 && m.Halt == Running; limit-- {
		m.Step()
	}
}

// fault stops the machine, or only the process when it is not the first.
func (m *Machine) fault(why uint64) {
	if !m.Linux || m.self() == m.first() {
		m.Halt = why
		return
	}
	signal := uint64(11)
	if why == FaultInstr {
		signal = 4
	}
	m.Cycles++
	m.end(m.process, signal)
	m.schedule()
}

// read returns size bytes at addr, little endian.
func (m *Machine) read(addr uint64, size uint64) (uint64, bool) {
	if addr >= 1<<AddrBits || size > 1<<AddrBits-addr {
		return 0, false
	}
	if at := addr % PageSize; at+size <= PageSize { // in one page, as almost always
		p := m.at(addr)
		if p == nil {
			return 0, true
		}
		switch b := p.data[at:]; size {
		case 1:
			return uint64(b[0]), true
		case 2:
			return uint64(binary.LittleEndian.Uint16(b)), true
		case 4:
			return uint64(binary.LittleEndian.Uint32(b)), true
		case 8:
			return binary.LittleEndian.Uint64(b), true
		}
	}
	var v uint64
	for i := range size {
		a := addr + i
		if p := m.at(a); p != nil {
			v |= uint64(p.data[a%PageSize]) << (8 * i)
		}
	}
	return v, true
}

func (m *Machine) write(addr, size, v uint64) bool {
	if addr >= 1<<AddrBits || size > 1<<AddrBits-addr {
		return false
	}
	if at := addr % PageSize; at+size <= PageSize {
		switch b := m.page(addr).data[at:]; size {
		case 1:
			b[0] = byte(v)
			return true
		case 2:
			binary.LittleEndian.PutUint16(b, uint16(v))
			return true
		case 4:
			binary.LittleEndian.PutUint32(b, uint32(v))
			return true
		case 8:
			binary.LittleEndian.PutUint64(b, v)
			return true
		}
	}
	for i := range size {
		a := addr + i
		m.page(a).data[a%PageSize] = byte(v >> (8 * i))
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
	// In Linux mode an instruction may be 16 bits long (the C extension).
	align, length := uint64(4), uint64(4)
	if m.Linux {
		align = 2
	}
	if m.PC%align != 0 {
		m.fault(FaultPC)
		return
	}
	word, ok := m.read(m.PC, 2)
	if ok && (!m.Linux || word&3 == 3) {
		word, ok = m.read(m.PC, 4)
	}
	if !ok {
		m.fault(FaultMemory)
		return
	}
	in := uint32(word)
	if m.Linux && in&3 != 3 {
		if in = short[uint16(in)]; in == 0 {
			m.fault(FaultInstr)
			return
		}
		length = 2
	}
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
	next := m.PC + length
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
	case 0x0f: // FENCE and FENCE.I: one hart, and every step reads its instruction from memory
		if f3 > 1 {
			m.fault(FaultInstr)
			return
		}
		writes = false
	case 0x2f: // atomics, in Linux mode only
		if !m.Linux {
			m.fault(FaultInstr)
			return
		}
		v, why := m.atomic(in, rs1, rs2)
		if why != Running {
			m.fault(why)
			return
		}
		result = v
	case 0x07, 0x27, 0x43, 0x47, 0x4b, 0x4f, 0x53: // floating point, in Linux mode only
		if !m.Linux {
			m.fault(FaultInstr)
			return
		}
		v, toX, why := m.float(in, rs1)
		if why != Running {
			m.fault(why)
			return
		}
		result, writes = v, toX
	case 0x73: // ECALL, and in Linux mode the control registers
		if m.Linux && f3 != 0 && f3 != 4 {
			v, why := m.csr(in, rs1)
			if why != Running {
				m.fault(why)
				return
			}
			result = v
			break
		}
		if in != 0x73 {
			m.fault(FaultInstr)
			return
		}
		writes = false
		if m.Linux {
			m.Cycles += CallSteps
			if !m.syscall() {
				return
			}
			if !m.again {
				t := &m.threads[m.current]
				t.waiting, t.moved = false, 0
				if t.tried { // it has its answer: now the signal
					t.tried, m.resched = false, true
				}
			}
		} else if !m.call() {
			return
		}
	default:
		m.fault(FaultInstr)
		return
	}
	if next%align != 0 { // a jump to the middle of an instruction: nothing is written
		m.fault(FaultPC)
		return
	}
	if writes && rd != 0 {
		m.X[rd] = result
	}
	m.PC = next
	m.Cycles++
	if m.Linux {
		if m.ran++; m.resched || (m.ran >= quantum && (len(m.threads) > 1 || m.alarms)) {
			m.schedule()
		}
	}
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
	if m.X[17] != CallExit {
		m.fault(FaultCall)
		return false
	}
	m.Halt, m.Exit = Exited, m.X[10]
	m.Cycles++
	return false
}

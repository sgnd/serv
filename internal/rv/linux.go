package rv

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// Linux mode: the machine answers the Linux system calls of one program
// itself, so a program compiled for Linux on RISC-V runs unchanged, with no
// Linux kernel inside. Threads take turns in an order fixed by the count of
// steps, never by time. The clock counts the machine's own steps and jumps
// ahead when every thread sleeps. There are no files and no network. What the program reads from
// standard input is the input of the run; what it writes to standard output
// is the output.
//
// The judge on the chain (contracts/ServStep.sol) does not know this mode
// yet: a run in Linux mode cannot be disputed, and the court refuses it.

// Where things are in the memory of a Linux program.
const (
	OutputBase = 0x5000_0000 // what the program wrote
	stackTop   = 0x7ff0_0000 // the stack grows down from here
	kernelBase = 0x7ff0_1000 // the machine's own notes, below
	mmapBase   = 0x8000_0000 // memory the program asks for, upward
	mmapEnd    = 0xffff_0000

	kMmapNext    = kernelBase      // next free address for mmap
	kInputRead   = kernelBase + 8  // bytes of input already read
	kInputSize   = kernelBase + 16 // bytes of input
	kOutputLen   = kernelBase + 24 // bytes of output written
	kEventSet    = kernelBase + 32 // 1 when the event file has been written to
	kEventData   = kernelBase + 40 // what the program wants back with that event
	kRandomCount = kernelBase + 48 // blocks of "random" bytes handed out

	// The two files a program can make: a poller and an event file. A Go
	// program makes them to wake its own sleeping threads.
	fdPoller = 3
	fdEvent  = 4
)

// Linux error numbers, returned negated.
const (
	ePERM     = 1
	eNOENT    = 2
	eBADF     = 9
	eAGAIN    = 11
	eTIMEDOUT = 110
	eNOMEM    = 12
	eINVAL    = 22
	eNOSYS    = 38
)

// LoadELF starts a statically linked Linux program for RISC-V (64 bit) in
// Linux mode, with these arguments, this environment and this input.
func LoadELF(program []byte, args, env []string, input []byte) (*Machine, error) {
	// The file is read here, field by field, so that every node accepts
	// and refuses the same files whatever it was built with.
	const (
		headerSize  = 64
		segmentSize = 56
		typeExec    = 2
		riscv       = 243
		load        = 1
		dynamic     = 2
		interpreter = 3
		maxSegments = 64
	)
	le := binary.LittleEndian
	if len(program) < headerSize || string(program[:4]) != "\x7fELF" || program[4] != 2 || program[5] != 1 ||
		le.Uint16(program[16:]) != typeExec || le.Uint16(program[18:]) != riscv {
		return nil, errors.New("the program must be a statically linked executable for 64-bit RISC-V")
	}
	if len(input) > MaxIO {
		return nil, fmt.Errorf("input above %d bytes", MaxIO)
	}
	size := uint64(len(program))
	offset, count := le.Uint64(program[32:]), uint64(le.Uint16(program[56:]))
	if le.Uint16(program[54:]) != segmentSize || count > maxSegments || offset > size || count*segmentSize > size-offset {
		return nil, errors.New("the program's list of segments is broken")
	}
	m := &Machine{Linux: true, PC: le.Uint64(program[24:])}
	for i := range count {
		seg := program[offset+i*segmentSize:]
		from, vaddr, filesz, memsz := le.Uint64(seg[8:]), le.Uint64(seg[16:]), le.Uint64(seg[32:]), le.Uint64(seg[40:])
		switch le.Uint32(seg) {
		case interpreter, dynamic:
			return nil, errors.New("the program must be statically linked")
		case load:
			if filesz > memsz || from > size || filesz > size-from {
				return nil, errors.New("the program names more bytes than it has")
			}
			if vaddr >= OutputBase || memsz > OutputBase-vaddr {
				return nil, errors.New("the program does not fit below the output area")
			}
			m.Load(vaddr, program[from:from+filesz]) // fits: checked above
		}
	}
	m.Load(InputBase, input) // fits: checked above
	m.write(kInputSize, 8, uint64(len(input)))
	m.write(kMmapNext, 8, mmapBase)

	// The stack as Linux hands it to a program: the argument count, pointers
	// to the arguments, to the environment, and the auxiliary vector.
	if len(args) == 0 {
		args = []string{"app"}
	}
	// GODEBUG: a Go program must not assume that memory it gave back reads
	// as zero, because the machine never takes memory away.
	env = append(slices.Clone(env), "GODEBUG=madvdontneed=0,asyncpreemptoff=1")
	at := uint64(stackTop)
	push := func(s string) uint64 {
		at -= uint64(len(s) + 1)
		m.Load(at, append([]byte(s), 0))
		return at
	}
	var argv, envp []uint64
	for _, a := range args {
		argv = append(argv, push(a))
	}
	for _, e := range env {
		envp = append(envp, push(e))
	}
	at -= 16
	random := at // AT_RANDOM: 16 bytes, the same in every run
	m.Load(random, []byte("serv has no dice"))
	words := []uint64{uint64(len(argv))}
	words = append(append(words, argv...), 0)
	words = append(append(words, envp...), 0)
	words = append(words, 6, PageSize, 25, random, 0, 0) // AT_PAGESZ, AT_RANDOM, AT_NULL
	at = (at - uint64(8*len(words))) &^ 15
	for i, w := range words {
		m.write(at+uint64(8*i), 8, w)
	}
	m.X[2] = at
	m.threads = []thread{{}} // the first thread; its registers are the machine's
	return m, nil
}

// failed is how a system call answers an error: the error number, negated.
func failed(errno uint64) uint64 { return -errno }

func (m *Machine) kernel(addr uint64) uint64 {
	v, _ := m.read(addr, 8) // the machine's own notes are always in memory
	return v
}

// inMemory reports whether n bytes at addr are inside the address space.
func inMemory(addr, n uint64) bool {
	return addr < 1<<AddrBits && n <= 1<<AddrBits-addr
}

// syscall answers one Linux system call: the number is in a7, the arguments
// in a0 to a5, the answer goes to a0 (a negative number is an error). It
// reports false when the machine halted.
func (m *Machine) syscall() bool {
	a0, a1, a2 := m.X[10], m.X[11], m.X[12]
	fail := func(errno uint64) uint64 { return -errno }
	if ret, handled := m.netCall(); handled {
		m.X[10] = ret
		return true
	}
	if ret, handled := m.fileCall(); handled {
		m.X[10] = ret
		return true
	}
	var ret uint64
	switch m.X[17] {
	case 278: // getrandom(buffer, length, flags)
		ret = m.random(a0, a1)
	case 93: // exit: this thread ends; the program ends with its last thread
		t := &m.threads[m.current]
		t.dead = true
		if t.clearTID != 0 {
			m.write(t.clearTID, 4, 0)
			m.wake(t.clearTID, 1)
		}
		alive := false
		for i := range m.threads {
			alive = alive || !m.threads[i].dead
		}
		if alive {
			m.resched = true
			return true
		}
		fallthrough
	case 94: // exit_group
		m.flushAll()
		m.Halt, m.Exit = Exited, a0&0xff
		m.Cycles++
		return false
	case 64: // write(fd, buffer, length): standard output and error are the output
		done := m.kernel(kOutputLen)
		switch {
		case a0 == fdEvent: // the event is set; a thread that polls wakes
			m.write(kEventSet, 8, 1)
			m.wake(kEventSet, 1)
			ret = a2
		case a0 != 1 && a0 != 2:
			ret = fail(eBADF)
		case !inMemory(a1, a2):
			ret = fail(eINVAL)
		case a0 == 2: // standard error: kept apart, and cut off when it is full
			for i := range min(a2, MaxIO-min(uint64(len(m.errors)), MaxIO)) {
				b, _ := m.read(a1+i, 1) // in range: checked above
				m.errors = append(m.errors, byte(b))
			}
			m.charge(a2)
			ret = a2
		case done > MaxIO || a2 > MaxIO-done: // the program can write over the machine's notes: trust none
			ret = fail(eNOMEM)
		default:
			for i := range a2 {
				b, _ := m.read(a1+i, 1) // in range: checked above
				m.write(OutputBase+done+i, 1, b)
			}
			m.write(kOutputLen, 8, done+a2)
			m.charge(a2)
			ret = a2
		}
	case 63: // read(fd, buffer, length): standard input is the input
		done, size := m.kernel(kInputRead), m.kernel(kInputSize)
		switch {
		case a0 == fdEvent && a2 >= 8 && inMemory(a1, 8): // takes the event away
			m.write(a1, 8, m.kernel(kEventSet))
			m.write(kEventSet, 8, 0)
			ret = 8
		case a0 != 0:
			ret = fail(eBADF)
		case !inMemory(a1, a2):
			ret = fail(eINVAL)
		default:
			size = min(size, MaxIO) // the program can write over the machine's notes: trust none
			n := min(a2, size-min(done, size))
			for i := range n {
				b, _ := m.read(InputBase+done+i, 1)
				m.write(a1+i, 1, b)
			}
			m.write(kInputRead, 8, done+n)
			m.charge(n)
			ret = n
		}
	case 222: // mmap(address, length, protection, flags, fd, offset)
		const mapFixed = 0x10
		length := (a1 + PageSize - 1) &^ (PageSize - 1)
		next := m.kernel(kMmapNext)
		switch {
		case m.X[13]&mapFixed != 0: // inside memory the program already has
			if !inMemory(a0, length) {
				ret = fail(eNOMEM)
			} else {
				ret = a0
			}
		case length == 0 || length > mmapEnd-next:
			ret = fail(eNOMEM)
		default:
			m.write(kMmapNext, 8, next+length)
			ret = next
		}
	case 215: // munmap(address, length): the memory is gone, and reads as zero when handed out again
		length := (a1 + PageSize - 1) &^ (PageSize - 1)
		next := m.kernel(kMmapNext)
		if a0 >= mmapBase && a0%PageSize == 0 && a0 <= next && length <= next-a0 {
			m.drop(a0, length)
			if a0+length == next { // the newest piece: its addresses are free again
				m.write(kMmapNext, 8, a0)
			}
		}
	case 113: // clock_gettime(clock, timespec): the clock counts the machine's steps
		if !inMemory(a1, 16) {
			ret = fail(eINVAL)
		} else {
			now := m.now()
			if a0 == 0 { // the wall clock; every other clock only counts
				now += m.epoch
			}
			m.write(a1, 8, now/1e9)
			m.write(a1+8, 8, now%1e9)
		}
	case 123: // sched_getaffinity(pid, size, mask): one processor
		if a1 < 8 || !inMemory(a2, 8) {
			ret = fail(eINVAL)
		} else {
			m.write(a2, 8, 1)
			ret = 8
		}
	case 220: // clone(flags, stack, parent tid, tls, child tid): a new thread
		ret = m.clone(a0, a1, a2, m.X[13], m.X[14])
	case 98: // futex(address, operation, value, timeout)
		switch a1 & 0x7f {
		case 0: // wait while the word at the address still holds the value
			word, ok := m.read(a0, 4)
			switch {
			case !ok:
				ret = fail(eINVAL)
			case word != a2&0xffffffff:
				ret = fail(eAGAIN)
			default:
				m.block(a0, m.timeout(m.X[13]))
			}
		case 1: // wake
			ret = m.wake(a0, a2)
		default:
			ret = fail(eNOSYS)
		}
	case 101: // nanosleep(time)
		if a0 == 0 {
			ret = fail(eINVAL)
		} else {
			m.block(0, m.timeout(a0))
		}
	case 20: // epoll_create1
		ret = fdPoller
	case 19: // eventfd2
		ret = fdEvent
	case 21: // epoll_ctl(poller, operation, fd, event): only the event file can be polled
		switch {
		case a2 != fdEvent:
			ret = fail(ePERM)
		case a1 == 1 && inMemory(m.X[13], 16): // add
			data, _ := m.read(m.X[13]+8, 8)
			m.write(kEventData, 8, data)
		}
	case 22: // epoll_pwait(poller, events, max, timeout in milliseconds)
		timeout := int32(m.X[13])
		if n := m.pollSockets(a1, uint64(max(int32(a2), 0))); n > 0 {
			ret = n
			break
		}
		switch {
		case !inMemory(a1, 16) || int32(a2) < 1:
			ret = fail(eINVAL)
		case m.kernel(kEventSet) != 0:
			m.write(a1, 8, 1) // readable
			m.write(a1+8, 8, m.kernel(kEventData))
			ret = 1
		case timeout < 0:
			m.block(kEventSet, 0)
		case timeout > 0:
			m.block(kEventSet, m.now()+uint64(timeout)*1e6)
		}
	case 124: // sched_yield
		m.resched = true
	case 172: // getpid
		ret = 1
	case 96: // set_tid_address(address)
		m.threads[m.current].clearTID = a0
		ret = uint64(m.current) + 1
	case 178: // gettid
		ret = uint64(m.current) + 1
	case 57: // close
		if a0 >= firstFile {
			ret = fail(eBADF)
		}
	case 46, 62, 82: // ftruncate, lseek, fsync of what is not an open file
		ret = fail(eBADF)
	case 25, // fcntl: the three standard files are open and blocking
		115,           // clock_nanosleep
		129, 130, 131, // kill, tkill, tgkill
		132, 134, 135, // sigaltstack, rt_sigaction, rt_sigprocmask
		226, 233: // mprotect, madvise
	case 78, 80: // readlinkat, and fstat of a standard file: not there
		ret = fail(eNOENT)
	case 167, 258, 261: // prctl, riscv_hwprobe, prlimit64: not there, and programs cope
		ret = fail(eNOSYS)
	default:
		ret = fail(eNOSYS) // the same answer on every node
		if m.OnUnknownCall != nil {
			m.OnUnknownCall(m.X[17])
		}
	}
	m.X[10] = ret
	return true
}

// LinuxErrors is what a program in Linux mode wrote to standard error.
func (m *Machine) LinuxErrors() []byte { return slices.Clone(m.errors) }

// LinuxOutput is what a program in Linux mode wrote to standard output so far.
func (m *Machine) LinuxOutput() []byte {
	n := min(m.kernel(kOutputLen), MaxIO)
	out := make([]byte, n)
	for i := range out {
		v, _ := m.read(OutputBase+uint64(i), 1)
		out[i] = byte(v)
	}
	return out
}

// atomic runs an instruction of the A extension. A load-reserved marks its
// address; the store-conditional that follows writes only if the mark is
// still there. The mark goes when another thread gets its turn, so two
// threads cannot both win a compare-and-swap.
func (m *Machine) atomic(in uint32, rs1, rs2 uint64) (result uint64, why uint64) {
	f3 := in >> 12 & 7
	if f3 != 2 && f3 != 3 {
		return 0, FaultInstr
	}
	size := uint64(1) << f3
	if rs1%size != 0 || !inMemory(rs1, size) {
		return 0, FaultMemory
	}
	old, _ := m.read(rs1, size) // in range: checked above
	a, b := old, rs2
	if size == 4 {
		old = sext32(old)
		a, b = old, sext32(rs2)
	}
	var value uint64
	switch in >> 27 {
	case 2: // LR
		if in>>20&0x1f != 0 {
			return 0, FaultInstr
		}
		m.reserved = rs1 + 1
		return old, Running
	case 3: // SC
		held := m.reserved == rs1+1
		m.reserved = 0
		if !held {
			return 1, Running
		}
		m.write(rs1, size, rs2)
		return 0, Running
	case 1: // AMOSWAP
		value = b
	case 0: // AMOADD
		value = a + b
	case 4:
		value = a ^ b
	case 12:
		value = a & b
	case 8:
		value = a | b
	case 16:
		value = uint64(min(int64(a), int64(b)))
	case 20:
		value = uint64(max(int64(a), int64(b)))
	case 24, 28: // unsigned: compare the bits of the operand's own width
		ua, ub := a, b
		if size == 4 {
			ua, ub = uint64(uint32(a)), uint64(uint32(b))
		}
		if (ua < ub) == (in>>27 == 24) {
			value = a
		} else {
			value = b
		}
	default:
		return 0, FaultInstr
	}
	m.write(rs1, size, value)
	return old, Running
}

// thread is one thread of a Linux program while it is not the one running.
type thread struct {
	pc   uint64
	x    [32]uint64
	f    [32]uint64
	fcsr uint64

	dead     bool
	blocked  bool
	futex    uint64 // the address it waits on, or 0 for a plain sleep
	deadline uint64 // on the machine's clock; 0 is no deadline
	clearTID uint64 // where to write 0 and wake when it ends
}

// quantum is the number of steps a thread runs before another gets a turn.
const quantum = 50_000

// now is the machine's clock in nanoseconds: one per step, plus what the
// clock jumped while every thread slept.
func (m *Machine) now() uint64 { return m.Cycles + m.skipped }

// timeout reads a relative time and gives the deadline on the machine's
// clock; address 0 is no deadline.
func (m *Machine) timeout(addr uint64) uint64 {
	if addr == 0 {
		return 0
	}
	sec, ok1 := m.read(addr, 8)
	nsec, ok2 := m.read(addr+8, 8)
	if !ok1 || !ok2 || sec > 1<<32 {
		sec, nsec = 1<<32, 0
	}
	return m.now() + sec*1e9 + nsec%1e9 + 1 // never 0
}

func (m *Machine) clone(flags, stack, parentTID, tls, childTID uint64) uint64 {
	const (
		setTLS        = 0x80000
		parentSetTID  = 0x100000
		childClearTID = 0x200000
		childSetTID   = 0x1000000
		sharedMemory  = 0x100
		maxThreads    = 1024
	)
	if flags&sharedMemory == 0 { // a second process: not there
		return failed(eNOSYS)
	}
	if len(m.threads) >= maxThreads {
		return failed(eAGAIN)
	}
	t := thread{pc: m.PC + 4, x: m.X, f: m.F, fcsr: m.FCSR} // the call is never a short instruction
	t.x[2], t.x[10] = stack, 0
	if flags&setTLS != 0 {
		t.x[4] = tls
	}
	if flags&childClearTID != 0 {
		t.clearTID = childTID
	}
	m.threads = append(m.threads, t)
	tid := uint64(len(m.threads))
	if flags&parentSetTID != 0 {
		m.write(parentTID, 4, tid)
	}
	if flags&childSetTID != 0 {
		m.write(childTID, 4, tid)
	}
	return tid
}

// block puts the running thread to sleep until it is woken or its deadline
// comes. Its system call answers 0 when woken.
func (m *Machine) block(futex, deadline uint64) {
	t := &m.threads[m.current]
	t.blocked, t.futex, t.deadline = true, futex, deadline
	m.resched = true
}

// wake wakes up to count threads that wait on the address.
func (m *Machine) wake(addr, count uint64) uint64 {
	var woken uint64
	for i := range m.threads {
		t := &m.threads[i]
		if woken < count && t.blocked && !t.dead && t.futex == addr && addr != 0 {
			t.blocked, t.futex, t.deadline = false, 0, 0
			woken++
		}
	}
	return woken
}

// schedule gives the next thread its turn. It runs after a step, when the
// running thread slept, ended, yielded or used up its quantum.
func (m *Machine) schedule() {
	m.resched, m.ran, m.reserved = false, 0, 0
	me := &m.threads[m.current]
	me.pc, me.x, me.f, me.fcsr = m.PC, m.X, m.F, m.FCSR
	for {
		earliest, sleeper := uint64(0), -1
		for k := 1; k <= len(m.threads); k++ {
			i := (m.current + k) % len(m.threads)
			t := &m.threads[i]
			if t.dead {
				continue
			}
			if t.blocked && t.deadline != 0 && m.now() >= t.deadline {
				t.blocked, t.deadline = false, 0
				if t.futex != 0 && t.futex != kEventSet { // a poll that timed out answers 0
					t.x[10] = failed(eTIMEDOUT)
				}
				t.futex = 0
			}
			if !t.blocked {
				m.current = i
				m.PC, m.X, m.F, m.FCSR = t.pc, t.x, t.f, t.fcsr
				return
			}
			if t.deadline != 0 && (sleeper < 0 || t.deadline < earliest) {
				earliest, sleeper = t.deadline, i
			}
		}
		if m.rest() { // a server: it waits for a request, or is told its request has ended
			if m.Halt != Running {
				return
			}
			continue
		}
		if sleeper < 0 { // every thread waits for another, for ever
			m.Halt = FaultDeadlock
			return
		}
		m.skipped += earliest - m.now() // everyone sleeps: the clock jumps to the first alarm
	}
}

// drop takes whole pages out of memory: they read as zero again.
func (m *Machine) drop(addr, length uint64) {
	first, count := addr/PageSize, length/PageSize
	if count < uint64(len(m.pages)) {
		for n := first; n < first+count; n++ {
			delete(m.pages, n)
		}
		return
	}
	for n := range m.pages {
		if n >= first && n-first < count {
			delete(m.pages, n)
		}
	}
}

// bytesAStep is how many bytes a system call may move for the price of one
// step. Moving more costs more steps, so the step limit of a run also
// limits the work of its system calls.
const bytesAStep = 16

func (m *Machine) charge(moved uint64) { m.Cycles += moved / bytesAStep }

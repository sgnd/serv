package rv

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// Linux mode: the machine answers the Linux system calls of one program
// itself, so a program compiled for Linux on RISC-V runs unchanged, with no
// Linux kernel inside. Threads take turns in an order fixed by the count of
// steps, never by time. The clock counts the machine's own steps and jumps
// ahead when every thread sleeps. Files are in files.go, and
// what stands for a network in net.go. What the program reads from standard
// input is the input of the run; what it writes to standard output
// is the output.
//
// The judge on the chain (contracts/ServStep.sol) does not know this mode
// yet: a run in Linux mode cannot be disputed, and the court refuses it.

// Where things are in the memory of a Linux program.
const (
	programBase = 0x1000_0000 // a program that can be anywhere
	loaderBase  = 0x3000_0000 // the program that links it
	programEnd  = 0x5000_0000 // no part of a program is above
	stackTop    = 0x7ff0_0000 // the stack grows down from here
	kernelBase  = 0x7ff0_1000 // the machine's own notes, below
	mmapBase    = 0x8000_0000 // memory the program asks for, upward
	mmapEnd     = 0xffff_0000

	kMmapNext = kernelBase // next free address for mmap

	// anySocket is what a thread waits on that waits for something to happen
	// on any socket. Nothing is there: the program cannot wait on it itself.
	anySocket = kernelBase + 32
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
	eE2BIG    = 7
	eNOEXEC   = 8
	eRANGE    = 34
	eNODEV    = 19
	eNOTTY    = 25
	eNOSYS    = 38
)

// LoadELF starts a Linux program for RISC-V (64 bit) in Linux mode, with
// these arguments, this environment and this input. A program that is not
// statically linked names another one, its loader; files is where that is
// found, and may be nil for a program that needs none. room is the Room of
// the machine, which a loader larger than it is not read for.
func LoadELF(program []byte, args, env []string, input []byte, files Files, room int) (*Machine, error) {
	if len(input) > MaxIO {
		return nil, fmt.Errorf("input above %d bytes", MaxIO)
	}
	m := &Machine{Linux: true, Files: files, Room: room}
	if err := m.begin(program, args, env); err != nil {
		return nil, err
	}
	m.input = slices.Clone(input)
	return m, nil
}

// begin puts a program in the empty memory of m, ready for its first step.
func (m *Machine) begin(program []byte, args, env []string) error {
	files := m.Files
	main, err := m.loadImage(program, programBase)
	if err != nil {
		return err
	}
	start, base := main.entry, uint64(0)
	if main.loader != "" {
		var code []byte
		found := false
		if files != nil {
			name := m.rooted(strings.TrimPrefix(path.Clean("/"+main.loader), "/"))
			if aboveRoom(files, name, m.Room) {
				return fmt.Errorf("the loader %q is larger than the memory of the app", main.loader)
			}
			code, found = files.Read(name)
			m.charge(uint64(len(code)))
		}
		if !found {
			return fmt.Errorf("the program is not statically linked and needs its loader %q, which is not among the files of the app", main.loader)
		}
		loader, err := m.loadImage(code, loaderBase)
		if err != nil {
			return fmt.Errorf("the loader %q: %w", main.loader, err)
		}
		if loader.loader != "" {
			return fmt.Errorf("the loader %q needs a loader itself", main.loader)
		}
		start, base = loader.entry, loaderBase
	}
	m.PC = start
	m.write(kMmapNext, 8, mmapBase)

	// The stack as Linux hands it to a program: the argument count, pointers
	// to the arguments, to the environment, and the auxiliary vector.
	if len(args) == 0 {
		args = []string{"app"}
	}
	// GODEBUG: a Go program must not assume that memory it gave back reads
	// as zero, because the machine never takes memory away.
	if !slices.Contains(env, goDebug) { // a program started by another has it already
		env = append(slices.Clone(env), goDebug)
	}
	at := uint64(stackTop)
	push := func(s string) uint64 {
		m.Cycles += textSteps
		m.charge(uint64(len(s)))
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
	// What the kernel tells: AT_PHDR, AT_PHENT and AT_PHNUM (where the
	// segments of the program are listed), AT_PAGESZ, AT_BASE (where the
	// loader is), AT_ENTRY, AT_RANDOM, AT_NULL.
	words = append(words, 3, main.segments, 4, 56, 5, main.count, 6, PageSize, 7, base, 9, main.entry, 25, random, 0, 0)
	at = (at - uint64(8*len(words))) &^ 15
	for i, w := range words {
		m.write(at+uint64(8*i), 8, w)
	}
	m.X[2] = at
	m.threads = []thread{{}} // the first thread; its registers are the machine's
	return nil
}

const goDebug = "GODEBUG=madvdontneed=0,asyncpreemptoff=1"

// image is what loadImage found out about a program.
type image struct {
	entry    uint64 // where it starts
	segments uint64 // where its list of segments is in memory, and how many
	count    uint64
	loader   string // the program that links it, when it is not linked yet
}

// loadImage puts the parts of an ELF file in memory. A file that can be
// anywhere goes to base. The file is read here, field by field, so that
// every node accepts and refuses the same files whatever it was built with.
func (m *Machine) loadImage(program []byte, base uint64) (image, error) {
	const (
		headerSize  = 64
		segmentSize = 56
		typeExec    = 2
		typeShared  = 3 // can be anywhere
		riscv       = 243
		load        = 1
		interpreter = 3
		maxSegments = 64
	)
	le := binary.LittleEndian
	if len(program) < headerSize || string(program[:4]) != "\x7fELF" || program[4] != 2 || program[5] != 1 || le.Uint16(program[18:]) != riscv {
		return image{}, errors.New("the program must be an executable for 64-bit RISC-V")
	}
	switch le.Uint16(program[16:]) {
	case typeExec:
		base = 0
	case typeShared:
	default:
		return image{}, errors.New("the program must be an executable for 64-bit RISC-V")
	}
	size := uint64(len(program))
	offset, count := le.Uint64(program[32:]), uint64(le.Uint16(program[56:]))
	if le.Uint16(program[54:]) != segmentSize || count > maxSegments || offset > size || count*segmentSize > size-offset {
		return image{}, errors.New("the program's list of segments is broken")
	}
	img := image{entry: base + le.Uint64(program[24:]), count: count}
	var loaded uint64
	for i := range count {
		seg := program[offset+i*segmentSize:]
		from, vaddr, filesz, memsz := le.Uint64(seg[8:]), le.Uint64(seg[16:]), le.Uint64(seg[32:]), le.Uint64(seg[40:])
		switch le.Uint32(seg) {
		case interpreter:
			if from > size || filesz > size-from || filesz < 2 || filesz > maxPath {
				return image{}, errors.New("the program names a loader it does not hold the name of")
			}
			img.loader = string(program[from : from+filesz-1]) // ends with a NUL
		case load:
			if filesz > memsz || from > size || filesz > size-from {
				return image{}, errors.New("the program names more bytes than it has")
			}
			if loaded += filesz; loaded > size { // the same bytes many times: no linker does that
				return image{}, errors.New("the program loads more bytes than it has")
			}
			m.charge(filesz)
			if vaddr >= programEnd-base || memsz > programEnd-base-vaddr {
				return image{}, errors.New("the program is too large, or asks for a place it cannot have")
			}
			m.Load(base+vaddr, program[from:from+filesz]) // fits: checked above
			if offset >= from && offset-from < filesz {
				img.segments = base + vaddr + offset - from
			}
		}
	}
	return img, nil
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
	if n := m.X[17]; n >= 65 && n <= 70 || n == 286 || n == 287 { // readv, writev, pread64, pwrite64, preadv, pwritev, preadv2, pwritev2
		if ret := m.vector(); !m.again { // else it is made once more, with what it was given
			m.X[10] = ret
		}
		return true
	}
	if m.X[17] == 139 { // rt_sigreturn: every register is as it was
		m.back()
		m.Cycles++
		if m.Halt == Running {
			m.schedule()
		}
		return false
	}
	for _, calls := range []func() (uint64, bool){m.numberCall, m.processCall, m.commonCall, m.signalCall} {
		if ret, handled := calls(); handled {
			if !m.again {
				m.threads[m.current].unmask()
				m.X[10] = ret
			}
			return m.Halt == Running
		}
	}
	if ret, handled := m.netCall(); handled {
		if !m.again { // else the call is made once more when the thread wakes
			m.threads[m.current].unmask()
			m.X[10] = ret
		}
		return true
	}
	ret, handled := m.fileCall()
	if w, ok := m.Files.(Worker); ok {
		m.Cycles += w.Work()
	}
	if handled {
		if !m.again {
			m.X[10] = ret
		}
		return true
	}
	switch m.X[17] {
	case 278: // getrandom(buffer, length, flags)
		ret = m.random(a0, a1)
	case 93: // exit: this thread ends; the program ends with its last thread
		t, me := &m.threads[m.current], m.self()
		t.dead = true
		if t.clearTID != 0 {
			m.write(t.clearTID, 4, 0)
			m.wake(t.clearTID, 1)
		}
		alive := false
		for i := range m.threads {
			o := &m.threads[i]
			alive = alive || !o.dead && m.owner(o) == me
		}
		if alive {
			if uint64(m.current)+1 != me.id { // its place can be taken
				t.process = nil
			}
			m.resched = true
			return true
		}
		fallthrough
	case 94: // exit_group
		m.end(m.self(), a0&0xff<<8)
		if m.Halt != Running {
			m.Cycles++
			return false
		}
		return true
	case 222: // mmap(address, length, protection, flags, fd, offset)
		const (
			mapShared    = 1
			mapFixed     = 0x10
			mapAnonymous = 0x20
		)
		if f := m.file(m.X[14]); m.X[13]&mapAnonymous == 0 && f != nil && f.shared != 0 {
			ret = m.mapMemory(f, a1, a2, m.X[13], m.X[15])
			break
		}
		var content *stored // the file, when it is the memory of one
		if flags := m.X[13]; flags&mapAnonymous == 0 {
			const shared, write = 1, 2
			f := m.file(m.X[14])
			switch {
			case f == nil:
				ret = fail(eBADF)
			case f.folder || flags&shared != 0 && a2&write != 0: // memory that is written back to a file: not there
				ret = fail(eNODEV)
			case m.X[15]%PageSize != 0:
				ret = fail(eINVAL)
			default:
				content = f.stored
			}
			if ret != 0 {
				break
			}
		}
		length := (a1 + PageSize - 1) &^ (PageSize - 1)
		next := m.kernel(kMmapNext)
		switch {
		case m.X[13]&(mapShared|mapAnonymous) == mapShared|mapAnonymous && m.X[13]&mapFixed == 0: // for this process and those it starts
			p, wrong := m.newPiece(a1)
			if p == nil {
				ret = fail(wrong)
				break
			}
			m.has(p)
			ret = p.from
		case m.X[13]&mapFixed != 0 && a0 < commonEnd && a0+length > commonBase:
			ret = fail(eINVAL)
		case m.X[13]&mapFixed != 0: // over what is there
			if a0%PageSize != 0 || a1 == 0 {
				ret = fail(eINVAL)
			} else if !inMemory(a0, length) {
				ret = fail(eNOMEM)
			} else {
				m.drop(a0, length) // new memory reads as zero
				ret = a0
				if a0 >= mmapBase && a0+length > next && a0+length <= mmapEnd { // what is handed out next is above it
					m.write(kMmapNext, 8, a0+length)
				}
			}
		case length == 0 || length > mmapEnd-next:
			ret = fail(eNOMEM)
		default:
			m.write(kMmapNext, 8, next+length)
			ret = next
		}
		if int64(ret) > 0 && content != nil {
			from := min(m.X[15], content.size())
			n := min(a1, content.size()-from)
			m.charge(n)
			m.loadFile(ret, content, from, n) // fits: checked above
		}
	case 215: // munmap(address, length): the memory is gone, and reads as zero when handed out again
		length := (a1 + PageSize - 1) &^ (PageSize - 1)
		next := m.kernel(kMmapNext)
		if p := m.pieceAt(a0); p != nil && (p.length == length || p.file) {
			m.gives(m.self().memory, p.id, 1)
		}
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
		case 0, 9: // wait while the word at the address still holds the value
			deadline := uint64(0)
			if at := m.X[13]; at != 0 && a1&0x7f == 9 { // until a time, on the clock a1 names
				deadline = max(m.until(at, a1&0x100 != 0), 1)
			} else {
				deadline = m.timeout(at)
			}
			word, ok := m.read(a0, 4)
			switch {
			case !ok:
				ret = fail(eINVAL)
			case word != a2&0xffffffff:
				ret = fail(eAGAIN)
			default:
				m.block(a0, deadline)
			}
		case 1, 10: // wake
			ret = m.wake(a0, a2)
		case 3, 4: // wake some, and let others wait on another address: (.., wake, move, to, value)
			if word, ok := m.read(a0, 4); a1&0x7f == 4 && (!ok || word != m.X[15]&0xffffffff) {
				ret = fail(eAGAIN)
				break
			}
			ret = m.wake(a0, a2)
			moved := uint64(0)
			for i := range m.threads {
				if t := &m.threads[i]; moved < m.X[13] && t.blocked && !t.dead && t.futex == a0 && a0 != 0 && (m.owner(t) == m.self() || isCommon(a0>>pageBits)) {
					t.futex = m.X[14]
					moved++
				}
			}
			ret += moved
		default:
			ret = fail(eNOSYS)
		}
	case 101: // nanosleep(time)
		if a0 == 0 {
			ret = fail(eINVAL)
		} else {
			m.block(0, m.timeout(a0))
		}
	case 124: // sched_yield
		m.resched = true
	case 96: // set_tid_address(address)
		m.threads[m.current].clearTID = a0
		ret = uint64(m.current) + 1
	case 63, 64, 80: // read, write, fstat of what is not open
		ret = fail(eBADF)
	case 46, 62, 82: // ftruncate, lseek, fsync of what is not an open file
		switch {
		case m.sock(a0) == nil:
			ret = fail(eBADF)
		case m.X[17] == 62:
			ret = fail(eSPIPE)
		default:
			ret = fail(eINVAL)
		}
	case 115: // clock_nanosleep(clock, flags, time)
		switch {
		case a2 == 0:
			ret = fail(eINVAL)
		case a1&1 == 0:
			m.block(0, m.timeout(a2))
		default: // until a time
			if at := m.until(a2, a0 == 0); at > m.now() {
				m.block(0, at)
			}
		}
	case 17: // getcwd(buffer, size)
		text := append([]byte("/"+m.Folder), 0)
		switch {
		case a1 < uint64(len(text)):
			ret = fail(eRANGE)
		case !inMemory(a0, uint64(len(text))):
			ret = fail(eFAULT)
		default:
			m.Load(a0, text)
			ret = uint64(len(text))
		}
	case 221: // execve(program, arguments, environment)
		return m.exec(a0, a1, a2)
	case 160: // uname(answer): six texts of 65 bytes
		if !inMemory(a0, 6*65) {
			ret = fail(eINVAL)
			break
		}
		for i, text := range []string{"Linux", "app", "6.0.0", "serv", "riscv64", ""} {
			field := make([]byte, 65)
			copy(field, text)
			m.Load(a0+uint64(i)*65, field)
		}
	case 214: // brk: a program asks for memory with mmap
	case 99, // set_robust_list
		166,      // umask
		223,      // fadvise64
		226, 233: // mprotect, madvise
	case 29: // ioctl: there is no terminal
		ret = fail(eNOTTY)
	case 73: // ppoll(list, count, time, signals)
		ret = m.ppoll(a0, a1, a2)
		if !m.again {
			m.threads[m.current].unmask()
		}
	case 72: // pselect6(count, to read, to write, others, time, signals)
		ret = m.pselect(a0, a1, a2, m.X[13], m.X[14], m.X[15])
		if m.again {
			ret = a0 // the first argument again, for the call that follows
		} else {
			m.threads[m.current].unmask()
		}
	case 114: // clock_getres(clock, timespec)
		if a1 != 0 && inMemory(a1, 16) {
			m.write(a1, 8, 0)
			m.write(a1+8, 8, 1)
		}
	case 163, 261: // getrlimit(what, answer), prlimit64(process, what, new, answer)
		what, answer := a0, a1
		if m.X[17] == 261 {
			what, answer = a1, m.X[13]
		}
		limit := ^uint64(0) // none
		switch what {
		case 3: // the stack
			limit = 8 << 20
		case 7: // files and sockets
			limit = maxNumbers
		}
		if answer != 0 && !inMemory(answer, 16) {
			ret = fail(eFAULT)
		} else if answer != 0 {
			m.write(answer, 8, limit)
			m.write(answer+8, 8, limit)
		}
	case 90, 216, 425: // capget, mremap, io_uring_setup: not there, and programs cope
		ret = fail(eNOSYS)
	case 258: // riscv_hwprobe: not there, and programs cope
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
func (m *Machine) LinuxOutput() []byte { return slices.Clone(m.output) }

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
	again    bool   // its system call is made once more when it wakes
	waiting  bool   // it made that call before; until is when it has waited long enough, or 0
	until    uint64
	tried    bool   // its call is made once more before a signal ends it
	moved    uint64 // how much of a write to a pipe is done
	held     bool   // until a process it started has memory of its own

	process   *process // nil is the first
	mask      uint64   // signals that wait
	before    uint64   // the mask for after a wait with another one
	masked    bool     // before is there
	pending   uint64   // signals for this thread alone
	stack     uint64   // where handlers run that ask for it
	stackSize uint64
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

// until reads a time of a clock, the wall clock or the one that counts, and
// gives it on the machine's clock.
func (m *Machine) until(addr uint64, wall bool) uint64 {
	sec, ok1 := m.read(addr, 8)
	nsec, ok2 := m.read(addr+8, 8)
	if !ok1 || !ok2 || sec > 1<<33 {
		sec, nsec = 1<<33, 0
	}
	at := sec*1e9 + nsec%1e9
	if wall {
		at -= min(at, m.epoch)
	}
	return at
}

// block puts the running thread to sleep until it is woken or its deadline
// comes. Its system call answers 0 when woken.
func (m *Machine) block(futex, deadline uint64) {
	t := &m.threads[m.current]
	t.blocked, t.futex, t.deadline = true, futex, deadline
	m.resched = true
}

// retry puts the running thread to sleep until something happens on a
// socket, and has it make its system call once more then. With a deadline
// the call answers 0 when that comes first.
func (m *Machine) retry(deadline uint64) {
	t := &m.threads[m.current]
	if !t.waiting { // else it waits on, as long as it wanted to at first
		t.waiting, t.until = true, deadline
	}
	m.block(anySocket, t.until)
	t.tried = m.comes(t) != 0
	m.again = true
}

// wake wakes up to count threads that wait on the address.
func (m *Machine) wake(addr, count uint64) uint64 {
	var woken uint64
	me := m.self()
	m.Cycles += uint64(len(m.threads)) / 8
	for i := range m.threads {
		t := &m.threads[i]
		if woken < count && t.blocked && !t.dead && t.futex == addr && addr != 0 && (addr == anySocket || isCommon(addr>>pageBits) || m.owner(t).memory == me.memory) {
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
	if m.again { // the call it made was not answered: it stands before it
		m.PC -= 4 // also in the machine: a server that waits comes here again with it
		me.pc, me.again, m.again = m.PC, true, false
	}
look:
	for {
		earliest, sleeper := m.ring(), -1
		if earliest != 0 {
			sleeper = 0
		}
		m.Cycles += 1 + uint64(len(m.threads))/4
		for k := 1; k <= len(m.threads); k++ {
			i := (m.current + k) % len(m.threads)
			t := &m.threads[i]
			if t.dead || t.held {
				continue
			}
			if (t.blocked || t.again) && m.comes(t) != 0 {
				if t.again && !t.tried { // its call may have an answer by now: that comes first
					t.blocked, t.futex, t.deadline, t.tried = false, 0, 0, true
				} else {
					m.interrupt(t)
				}
			}
			if t.blocked && t.deadline != 0 && m.now() >= t.deadline {
				t.blocked, t.deadline = false, 0
				if t.again { // it waited long enough: the call answers 0
					t.unmask()
					t.tried = false
					if t.x[17] == 72 { // its answer is written to memory
						continue look
					}
					t.x[10] = failed(eAGAIN) * b2u(t.x[17] == 137)
					t.pc, t.again, t.waiting = t.pc+4, false, false
				} else if t.futex != 0 {
					t.x[10] = failed(eTIMEDOUT)
				}
				t.futex = 0
			}
			if !t.blocked {
				t.again = false
				m.current = i
				m.turn(m.owner(t))
				m.PC, m.X, m.F, m.FCSR = t.pc, t.x, t.f, t.fcsr
				if !t.tried && m.comes(t) != 0 && !m.take() {
					if m.Halt != Running {
						return
					}
					continue look // its process ended
				}
				return
			}
			if t.deadline != 0 && (sleeper < 0 || t.deadline < earliest) {
				earliest, sleeper = t.deadline, i
			}
		}
		if m.rest(sleeper >= 0, earliest) { // a server: it waits for a request, or is told its request has ended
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
	clear(m.near[:])
	m.Cycles += 2 * min(count, uint64(len(m.pages))) // the pages it looks at
	if count < uint64(len(m.pages)) {
		for n := first; n < first+count; n++ {
			delete(m.pages, n)
			delete(m.mine, n)
			m.unshare(n)
		}
		return
	}
	for n := range m.pages {
		if n >= first && n-first < count {
			delete(m.pages, n)
			delete(m.mine, n)
			m.unshare(n)
		}
	}
}

// BytesAStep is how many bytes a system call may move for the price of one
// step. Moving more costs more steps, so the step limit of a run also
// limits the work of its system calls.
const BytesAStep = 16

// What a program pays in steps for work that is not an instruction of its
// own: CallSteps for every system call, and PageSteps for every page of memory
// it did not have. The hash does not tell a page of zeros from one that is not
// there, so a machine is only ever made by running the same steps, never from
// its memory alone. These two and BytesAStep are exported so that a runtime
// outside this machine charges the same for the same work.
const (
	CallSteps = 50
	PageSteps = 128
)

// vector is readv, writev, pread64 and their kin: each is the plain call, for every
// piece or from another place.
func (m *Machine) vector() uint64 {
	const read, write, seek = 63, 64, 62
	fd, a1, a2, call := m.X[10], m.X[11], m.X[12], m.X[17]
	saved := m.X
	plain := func(number, a, b uint64) uint64 {
		m.X[17], m.X[10], m.X[11], m.X[12] = number, fd, a, b
		m.syscall()
		return m.X[10]
	}
	defer func() {
		ret := m.X[10]
		m.X = saved
		m.X[10] = ret
	}()
	if call == 67 || call == 68 { // pread64, pwrite64(file, buffer, length, offset)
		f := m.file(fd)
		if f == nil || f.folder {
			m.X[10] = failed(eBADF)
			return m.X[10]
		}
		was := f.pos
		f.pos = saved[13]
		n := plain(call-4, a1, a2)
		f.pos = was
		return n
	}
	if call >= 69 { // (file, pieces, count, offset, -, flags)
		f := m.file(fd)
		switch {
		case f == nil || f.folder:
			m.X[10] = failed(eBADF)
			return m.X[10]
		case call >= 286 && saved[15] != 0:
			m.X[10] = failed(eOPNOTSUPP)
			return m.X[10]
		case call < 286 || int64(saved[13]) != -1: // else from where the file is
			was := f.pos
			f.pos = saved[13]
			defer func() { f.pos = was }()
		}
		if saved[17] == 70 || saved[17] == 287 {
			call = 66
		} else {
			call = 65
		}
	}
	if a2 > 1024 || !inMemory(a1, 16*a2) {
		m.X[10] = failed(eINVAL)
		return m.X[10]
	}
	number := uint64(read)
	if call == 66 {
		number = write
	}
	m.Cycles += 15 * a2 // each is a call of its own
	var total uint64
	for i := range a2 {
		base, _ := m.read(a1+16*i, 8)
		length, _ := m.read(a1+16*i+8, 8)
		if length == 0 {
			continue
		}
		n := plain(number, base, length)
		if m.again && total > 0 { // what there is, is enough
			t := &m.threads[m.current]
			total += t.moved
			t.blocked, t.waiting, t.tried, t.moved, m.again = false, false, false, 0, false
			break
		}
		if m.again {
			return 0
		}
		if int64(n) < 0 {
			if total == 0 {
				return n
			}
			break
		}
		total += n
		if n < length || m.Halt != Running { // there can be no more room for the rest
			break
		}
	}
	m.X[10] = total
	return total
}

func (m *Machine) charge(moved uint64) { m.Cycles += moved / BytesAStep }

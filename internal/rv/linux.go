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
	OutputBase  = 0x5000_0000 // what the program wrote
	stackTop    = 0x7ff0_0000 // the stack grows down from here
	kernelBase  = 0x7ff0_1000 // the machine's own notes, below
	mmapBase    = 0x8000_0000 // memory the program asks for, upward
	mmapEnd     = 0xffff_0000

	kMmapNext    = kernelBase      // next free address for mmap
	kInputRead   = kernelBase + 8  // bytes of input already read
	kInputSize   = kernelBase + 16 // bytes of input
	kOutputLen   = kernelBase + 24 // bytes of output written
	kRandomCount = kernelBase + 48 // blocks of "random" bytes handed out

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
// found, and may be nil for a program that needs none.
func LoadELF(program []byte, args, env []string, input []byte, files Files) (*Machine, error) {
	if len(input) > MaxIO {
		return nil, fmt.Errorf("input above %d bytes", MaxIO)
	}
	m := &Machine{Linux: true, Files: files}
	if err := m.begin(program, args, env); err != nil {
		return nil, err
	}
	m.Load(InputBase, input) // fits: checked above
	m.write(kInputSize, 8, uint64(len(input)))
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
			code, found = files.Read(strings.TrimPrefix(path.Clean("/"+main.loader), "/"))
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
			if vaddr >= OutputBase-base || memsz > OutputBase-base-vaddr {
				return image{}, errors.New("the program does not fit below the output area")
			}
			m.Load(base+vaddr, program[from:from+filesz]) // fits: checked above
			if offset >= from && offset-from < filesz {
				img.segments = base + vaddr + offset - from
			}
		}
	}
	return img, nil
}

// fcntl answers the commands about an open file that do not depend on what
// it is: mode is what it was opened for.
func fcntl(command, mode uint64) uint64 {
	switch command {
	case 1: // F_GETFD: it would be closed when another program starts
		return 1
	case 2, 4: // F_SETFD, F_SETFL
		return 0
	case 3: // F_GETFL
		return mode
	}
	return failed(eINVAL) // a second number for a file, and locks: not there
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
	if n := m.X[17]; n == 65 || n == 66 || n == 67 { // readv, writev, pread64
		if ret := m.vector(); !m.again { // else it is made once more, with what it was given
			m.X[10] = ret
		}
		return true
	}
	if ret, handled := m.netCall(); handled {
		if !m.again { // else the call is made once more when the thread wakes
			m.X[10] = ret
		}
		return true
	}
	ret, handled := m.fileCall()
	if w, ok := m.Files.(Worker); ok {
		m.Cycles += w.Work()
	}
	if handled {
		m.X[10] = ret
		return true
	}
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
		case a0 != 1 && a0 != 2:
			ret = fail(eBADF)
		case !inMemory(a1, a2):
			ret = fail(eINVAL)
		case a0 == 2: // standard error: kept apart, and cut off when it is full
			m.errors = append(m.errors, m.bytes(a1, min(a2, MaxIO-min(uint64(len(m.errors)), MaxIO)))...) // in range: checked above
			m.charge(a2)
			ret = a2
		case done > MaxIO || a2 > MaxIO-done: // the program can write over the machine's notes: trust none
			ret = fail(eNOMEM)
		default:
			m.Load(OutputBase+done, m.bytes(a1, a2)) // in range: checked above
			m.write(kOutputLen, 8, done+a2)
			m.charge(a2)
			ret = a2
		}
	case 63: // read(fd, buffer, length): standard input is the input
		done, size := m.kernel(kInputRead), m.kernel(kInputSize)
		switch {
		case a0 != 0:
			ret = fail(eBADF)
		case !inMemory(a1, a2):
			ret = fail(eINVAL)
		default:
			size = min(size, MaxIO) // the program can write over the machine's notes: trust none
			n := min(a2, size-min(done, size))
			if n > 0 {
				m.Load(a1, m.bytes(InputBase+done, n))
			}
			m.write(kInputRead, 8, done+n)
			m.charge(n)
			ret = n
		}
	case 222: // mmap(address, length, protection, flags, fd, offset)
		const (
			mapFixed     = 0x10
			mapAnonymous = 0x20
		)
		var content []byte // of the file, when it is the memory of one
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
				content = f.data[min(m.X[15], uint64(len(f.data))):]
			}
			if ret != 0 {
				break
			}
		}
		length := (a1 + PageSize - 1) &^ (PageSize - 1)
		next := m.kernel(kMmapNext)
		switch {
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
		if int64(ret) > 0 && len(content) > 0 {
			n := min(a1, uint64(len(content)))
			m.Load(ret, content[:n]) // fits: checked above
			m.charge(n)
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
				if t := &m.threads[i]; moved < m.X[13] && t.blocked && !t.dead && t.futex == a0 && a0 != 0 {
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
	case 134: // rt_sigaction(signal, new, old): no signal ever comes
		if a2 != 0 && inMemory(a2, 24) {
			for i := uint64(0); i < 24; i += 8 {
				m.write(a2+i, 8, 0) // it was the default
			}
		}
	case 135: // rt_sigprocmask(how, new, old)
		if a2 != 0 && inMemory(a2, 8) {
			m.write(a2, 8, 0)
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
	case 25: // fcntl: the three standard files are open and blocking
		ret = fcntl(a1, 2)
		if a0 >= firstFile { // no such file: a program that closes all it has counts up to here
			ret = fail(eBADF)
		}
	case 99, // set_robust_list
		132,                // sigaltstack
		174, 175, 176, 177, // getuid, geteuid, getgid, getegid
		166,      // umask
		226, 233: // mprotect, madvise
	case 80: // fstat of a standard file: a device
		ret = fail(eBADF)
		if a0 <= 2 {
			ret = m.stat(a1, "", nil, false)
			m.write(a1+16, 4, 0o020666)
		}
	case 29: // ioctl: there is no terminal
		ret = fail(eNOTTY)
	case 73: // ppoll(list, count, time, signals)
		ret = m.ppoll(a0, a1, a2)
	case 129, 130, 131: // kill, tkill, tgkill: a program that gives up ends
		signal := a1
		if m.X[17] == 131 {
			signal = a2
		}
		if signal == 6 || signal == 9 {
			m.flushAll()
			m.Halt, m.Exit = Exited, 128+signal
			m.Cycles++
			return false
		}
	case 114: // clock_getres(clock, timespec)
		if a1 != 0 && inMemory(a1, 16) {
			m.write(a1, 8, 0)
			m.write(a1+8, 8, 1)
		}
	case 90, 163, 216, 425: // capget, getrlimit, mremap, io_uring_setup: not there, and programs cope
		ret = fail(eNOSYS)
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
	return m.bytes(OutputBase, n)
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
	again    bool   // its system call is made once more when it wakes
	waiting  bool   // it made that call before; until is when it has waited long enough, or 0
	until    uint64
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

// retry puts the running thread to sleep until something happens on a
// socket, and has it make its system call once more then. With a deadline
// the call answers 0 when that comes first.
func (m *Machine) retry(deadline uint64) {
	t := &m.threads[m.current]
	if !t.waiting { // else it waits on, as long as it wanted to at first
		t.waiting, t.until = true, deadline
	}
	m.block(anySocket, t.until)
	m.again = true
}

// wake wakes up to count threads that wait on the address.
func (m *Machine) wake(addr, count uint64) uint64 {
	var woken uint64
	m.Cycles += uint64(len(m.threads)) / 8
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
	if m.again { // the call it made was not answered: it stands before it
		m.PC -= 4 // also in the machine: a server that waits comes here again with it
		me.pc, me.again, m.again = m.PC, true, false
	}
	for {
		earliest, sleeper := uint64(0), -1
		m.Cycles += uint64(len(m.threads)) / 4
		for k := 1; k <= len(m.threads); k++ {
			i := (m.current + k) % len(m.threads)
			t := &m.threads[i]
			if t.dead {
				continue
			}
			if t.blocked && t.deadline != 0 && m.now() >= t.deadline {
				t.blocked, t.deadline = false, 0
				if t.again { // it waited long enough: the call answers 0
					t.pc, t.x[10], t.again, t.waiting = t.pc+4, 0, false, false
				} else if t.futex != 0 {
					t.x[10] = failed(eTIMEDOUT)
				}
				t.futex = 0
			}
			if !t.blocked {
				t.again = false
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
	clear(m.near[:])
	m.Cycles += 2 * min(count, uint64(len(m.pages))) // the pages it looks at
	if count < uint64(len(m.pages)) {
		for n := first; n < first+count; n++ {
			delete(m.pages, n)
			delete(m.mine, n)
		}
		return
	}
	for n := range m.pages {
		if n >= first && n-first < count {
			delete(m.pages, n)
			delete(m.mine, n)
		}
	}
}

// bytesAStep is how many bytes a system call may move for the price of one
// step. Moving more costs more steps, so the step limit of a run also
// limits the work of its system calls.
const bytesAStep = 16

// What a program pays in steps for work that is not an instruction of its
// own: every system call, and every page of memory it did not have. The hash
// does not tell a page of zeros from one that is not there, so a machine is
// only ever made by running the same steps, never from its memory alone.
const (
	callSteps = 50
	pageSteps = 128
)

// vector is readv, writev and pread64: each is the plain call, for every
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
	if call == 67 { // pread64(file, buffer, length, offset)
		f := m.file(fd)
		if f == nil || f.folder {
			m.X[10] = failed(eBADF)
			return m.X[10]
		}
		was := f.pos
		f.pos = saved[13]
		n := plain(read, a1, a2)
		f.pos = was
		return n
	}
	if a2 > 1024 || !inMemory(a1, 16*a2) {
		m.X[10] = failed(eINVAL)
		return m.X[10]
	}
	number := uint64(read)
	if call == 66 {
		number = write
	}
	m.Cycles += 5 * a2
	var total uint64
	for i := range a2 {
		base, _ := m.read(a1+16*i, 8)
		length, _ := m.read(a1+16*i+8, 8)
		if length == 0 {
			continue
		}
		n := plain(number, base, length)
		if m.again && total > 0 { // what there is, is enough
			m.threads[m.current].blocked, m.again = false, false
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
		if n < length {
			break
		}
	}
	m.X[10] = total
	return total
}

func (m *Machine) charge(moved uint64) { m.Cycles += moved / bytesAStep }

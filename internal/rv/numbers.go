package rv

import (
	"slices"
	"strconv"
	"strings"
)

// maxNumbers is how many files and sockets one process can have open.
const maxNumbers = 512

const (
	eSPIPE = 29

	closeOnExec = 0x80000 // the flag a file or a socket is made with
)

// number is what one of the numbers of a process stands for: a file or a
// socket, or neither when it is free. More than one number, also of other
// processes, can stand for the same.
type number struct {
	file   *openFile
	sock   *socket
	closes bool // when the process starts another program
}

func (n number) free() bool { return n.file == nil && n.sock == nil }

// taken counts one more number for what n stands for.
func (n number) taken() {
	switch {
	case n.file != nil:
		n.file.refs++
	case n.sock != nil:
		n.sock.refs++
	}
}

// entry is a number of the process whose turn it is; it is free when there
// is no such number.
func (m *Machine) entry(fd uint64) *number {
	p := m.self()
	if fd >= uint64(len(p.numbers)) {
		return &number{}
	}
	return &p.numbers[fd]
}

func (m *Machine) sock(fd uint64) *socket   { return m.entry(fd & 0xffffffff).sock }
func (m *Machine) file(fd uint64) *openFile { return m.entry(fd & 0xffffffff).file }
func closing(flags uint64) bool             { return flags&closeOnExec != 0 }
func (m *Machine) addFile(f *openFile, flags uint64) uint64 {
	return m.place(number{file: f, closes: closing(flags)}, 0)
}

func (m *Machine) addSocket(s *socket, flags uint64) uint64 {
	return m.place(number{sock: s, closes: closing(flags)}, 0)
}

// place gives n the first free number from least on.
func (m *Machine) place(n number, least uint64) uint64 {
	p := m.self()
	m.Cycles += uint64(len(p.numbers)) / 16
	fd := least
	for fd < uint64(len(p.numbers)) && !p.numbers[fd].free() {
		fd++
	}
	if fd >= maxNumbers {
		return failed(eMFILE)
	}
	for uint64(len(p.numbers)) <= fd {
		p.numbers = append(p.numbers, number{})
	}
	p.numbers[fd] = n
	n.taken()
	return fd
}

// close makes a number of a process free. It reports false when what was
// written to the file could not be kept.
func (m *Machine) close(p *process, fd uint64) bool {
	n := p.numbers[fd]
	p.numbers[fd] = number{}
	switch {
	case n.file != nil:
		n.file.refs--
		m.Cycles += uint64(len(n.file.locks)) / 8
		if slices.ContainsFunc(n.file.locks, func(l lock) bool { return l.process == p }) { // as Linux does: with any number of the file
			m.Cycles += uint64(len(n.file.locks))
			n.file.unlock(p, 0, ^uint64(0))
			m.wakeAll()
		}
		if n.file.shared != 0 && n.file.refs == 0 {
			m.closedMemory(n.file.shared)
		}
		return m.flush(n.file)
	case n.sock != nil:
		if n.sock.refs--; n.sock.refs == 0 {
			m.closed(n.sock)
		}
	}
	return true
}

// numberCall answers the system calls that treat files and sockets alike.
func (m *Machine) numberCall() (ret uint64, handled bool) {
	a0, a1, a2 := m.X[10]&0xffffffff, m.X[11], m.X[12]
	switch m.X[17] {
	case 23, 24, 25, 57:
		if m.entry(a0).free() {
			return failed(eBADF), true
		}
	}
	p, n := m.self(), *m.entry(a0)
	switch m.X[17] {
	case 23: // dup(number)
		n.closes = false
		return m.place(n, 0), true
	case 24: // dup3(number, new number, flags)
		a1 &= 0xffffffff
		switch {
		case a0 == a1:
			return failed(eINVAL), true
		case a1 >= maxNumbers:
			return failed(eBADF), true
		}
		n.taken() // before the other is closed: they can be the same
		if a1 < uint64(len(p.numbers)) {
			m.close(p, a1)
		}
		for uint64(len(p.numbers)) <= a1 {
			m.Cycles++
			p.numbers = append(p.numbers, number{})
		}
		n.closes = closing(a2)
		p.numbers[a1] = n
		return a1, true
	case 25: // fcntl(number, command, value)
		switch a1 {
		case 0, 1030: // F_DUPFD, F_DUPFD_CLOEXEC: a second number, at least a2
			if a2 >= maxNumbers {
				return failed(eINVAL), true
			}
			n.closes = a1 == 1030
			return m.place(n, a2), true
		case 1: // F_GETFD
			return b2u(n.closes), true
		case 2: // F_SETFD
			p.numbers[a0].closes = a2&1 != 0
			return 0, true
		}
		return 0, false
	case 57: // close(number)
		if !m.close(p, a0) {
			return failed(eIO), true
		}
		return 0, true
	case 436: // close_range(first, last, flags)
		const onlyMark = 4
		last := min(a1&0xffffffff, uint64(len(p.numbers))-1)
		for fd := a0; fd <= last && fd < uint64(len(p.numbers)); fd++ {
			m.Cycles++
			if a2&onlyMark != 0 {
				p.numbers[fd].closes = true
			} else {
				m.close(p, fd)
			}
		}
		return 0, true
	}
	return 0, false
}

// objects lists what all processes have open, each once, in the order of
// the processes and their numbers, and notes the place of each in it,
// counted from 1.
func (m *Machine) objects() (files []*openFile, socks []*socket) {
	m.self()
	m.looks++
	one := func(s *socket) {
		if s.look != m.looks {
			socks = append(socks, s)
			s.look, s.order = m.looks, uint64(len(socks))
		}
	}
	defer func() { // after all that has a number: what waits to be accepted
		for i := 0; i < len(socks); i++ {
			for _, c := range socks[i].queue {
				one(c)
			}
		}
	}()
	for _, p := range m.processes {
		for _, n := range p.numbers {
			switch {
			case n.sock != nil:
				one(n.sock)
			case n.file != nil && n.file.look != m.looks:
				files = append(files, n.file)
				n.file.look, n.file.order = m.looks, uint64(len(files))
			}
		}
	}
	if m.arriving != nil {
		one(m.arriving)
	}
	return files, socks
}

// walk is objects for a program that causes it: it is charged.
func (m *Machine) walk() (files []*openFile, socks []*socket) {
	for _, p := range m.processes {
		m.Cycles += uint64(len(p.numbers)) / 4
	}
	files, socks = m.objects()
	m.Cycles += uint64(len(socks)) / 4 // also those without a number
	return files, socks
}

func (m *Machine) walkFiles() []*openFile {
	files, _ := m.walk()
	return files
}

// grew notes that the machine holds n bytes more for the program outside
// its memory. Every few MiB it looks how much that is in all: it takes room
// as memory does.
func (m *Machine) grew(n uint64) {
	const often = 4 << 20
	if m.grown += n; m.grown < often {
		return
	}
	m.grown = 0
	m.walk()
	if m.Room > 0 && m.Halt == Running && m.Pages()+int(m.OpenSize()/PageSize) > m.Room {
		m.Halt = FaultRoom
	}
}

// device makes what the names in /dev stand for; found is false when name
// is none of them.
func (m *Machine) device(name string) (n number, found bool) {
	kind := uint64(0)
	name = m.seen(name)
	switch name {
	case "dev/null":
		kind = sockNull
	case "dev/zero":
		kind = sockZero
	case "dev/random", "dev/urandom":
		kind = sockRandom
	default:
		i := slices.Index([]string{"dev/stdin", "dev/stdout", "dev/stderr"}, name)
		if i < 0 {
			digits, ok := strings.CutPrefix(name, "dev/fd/")
			if !ok {
				digits, ok = strings.CutPrefix(name, "proc/self/fd/")
			}
			fd, err := strconv.ParseUint(digits, 10, 16)
			if !ok || err != nil {
				return number{}, false
			}
			i = int(fd)
		}
		n = *m.entry(uint64(i))
		return number{file: n.file, sock: n.sock}, !n.free()
	}
	return number{sock: &socket{kind: kind, waits: true}}, true
}

// deviceCall is read and write on the standard three and on what is in /dev.
func (m *Machine) deviceCall(s *socket, reads bool, addr, n uint64) uint64 {
	if !inMemory(addr, n) {
		return failed(eINVAL)
	}
	switch {
	case reads && s.kind == sockInput:
		n = min(n, uint64(len(m.input))-m.inputRead)
		m.Load(addr, m.input[m.inputRead:][:n])
		m.inputRead += n
	case reads && s.kind == sockNull:
		return 0
	case reads && s.kind == sockZero:
		n = min(n, MaxIO)
		m.Load(addr, make([]byte, n))
	case reads && s.kind == sockRandom:
		return m.random(addr, n)
	case reads:
		return failed(eBADF)
	case s.kind == sockInput:
		return failed(eBADF)
	case s.kind == sockErrors: // kept apart, and cut off when it is full
		m.errors = append(m.errors, m.bytes(addr, min(n, MaxIO-uint64(len(m.errors))))...)
		m.tell(true, addr, n)
	case s.kind == sockOutput:
		if n > MaxIO-uint64(len(m.output)) {
			return failed(eNOMEM)
		}
		m.output = append(m.output, m.bytes(addr, n)...)
		m.tell(false, addr, n)
	}
	m.charge(n)
	return n
}

// tell hands what the program prints to Printed.
func (m *Machine) tell(toErrors bool, addr, n uint64) {
	if m.Printed != nil && n > 0 {
		m.Printed(toErrors, m.bytes(addr, min(n, MaxIO)))
	}
}
